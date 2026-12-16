package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupPostgresDeadlockStore(t *testing.T) *RDBConfigStore {
	t.Helper()

	db, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Skipf("postgres not available: %v", err)
	}

	// Reset only this package's schema — other test packages share the same
	// database and must not lose their tables.
	require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+pgTestSchema+" CASCADE").Error)
	require.NoError(t, db.Exec("CREATE SCHEMA "+pgTestSchema).Error)
	require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))

	store := &RDBConfigStore{logger: bifrost.NewDefaultLogger(schemas.LogLevelInfo)}
	store.db.Store(db)
	store.migrateOnFreshFn = func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
		return fn(ctx, store.DB())
	}
	store.refreshPoolFn = func(ctx context.Context) error { return nil }

	return store
}

// TestPostgresRoutingRuleUpdateDeleteDoesNotDeadlock verifies routing rule update/delete races do not deadlock.
func TestPostgresRoutingRuleUpdateDeleteDoesNotDeadlock(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	installRoutingRuleDeadlockAmplifier(t, store.DB())

	for i := 0; i < 25; i++ {
		ruleID := fmt.Sprintf("route-deadlock-%02d", i)
		require.NoError(t, store.CreateRoutingRule(ctx, routingRuleFixture(ruleID, i, "openai")))

		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			<-start
			errs <- store.UpdateRoutingRule(ctx, routingRuleFixture(ruleID, i, "anthropic"))
		}()
		go func() {
			defer wg.Done()
			<-start
			errs <- store.DeleteRoutingRule(ctx, ruleID)
		}()

		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if isPostgresDeadlock(err) {
				t.Fatalf("routing rule update/delete deadlocked on iteration %d: %v", i, err)
			}
			if err != nil && !errors.Is(err, ErrNotFound) && !isUniqueRace(err) {
				t.Fatalf("unexpected routing rule race error on iteration %d: %v", i, err)
			}
		}
		_ = store.DeleteRoutingRule(ctx, ruleID)
	}
}

// TestPostgresProviderGraphConcurrentMutationsDoNotDeadlock verifies provider graph mutations avoid deadlocks.
func TestPostgresProviderGraphConcurrentMutationsDoNotDeadlock(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	require.NoError(t, seedProviderGraph(ctx, store))

	for i := 0; i < 20; i++ {
		start := make(chan struct{})
		errs := make(chan error, 3)
		var wg sync.WaitGroup
		wg.Add(3)

		go func(iter int) {
			defer wg.Done()
			<-start
			errs <- store.UpdateProvider(ctx, "openai", ProviderConfig{Keys: []schemas.Key{
				{ID: "pg-key-a", Name: "pg-openai-key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0},
				{ID: fmt.Sprintf("pg-key-new-%d", iter), Name: fmt.Sprintf("pg-openai-key-new-%d", iter), Value: *schemas.NewSecretVar("sk-new"), Weight: 1.0},
			}})
		}(i)
		go func() {
			defer wg.Done()
			<-start
			errs <- updateSeededProviderConfig(ctx, store)
		}()
		go func() {
			defer wg.Done()
			<-start
			errs <- store.DeleteProvider(ctx, "openai")
		}()

		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if isPostgresDeadlock(err) {
				t.Fatalf("provider graph mutation deadlocked on iteration %d: %v", i, err)
			}
			if err != nil && !errors.Is(err, ErrNotFound) && !isUniqueRace(err) && !isForeignKeyRace(err) {
				t.Fatalf("unexpected provider graph race error on iteration %d: %v", i, err)
			}
		}
		_ = seedProviderGraph(ctx, store)
	}
}

// TestPostgresVirtualKeyBudgetConcurrentMutationsDoNotDeadlock verifies VK budget edits avoid deadlocks.
func TestPostgresVirtualKeyBudgetConcurrentMutationsDoNotDeadlock(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	vkID, budgetID := seedVirtualKeyBudget(ctx, t, store)

	for i := 0; i < 30; i++ {
		start := make(chan struct{})
		errs := make(chan error, 3)
		var wg sync.WaitGroup
		wg.Add(3)

		go func(iter int) {
			defer wg.Done()
			<-start
			errs <- store.UpdateBudget(ctx, &tables.TableBudget{
				ID:            budgetID,
				MaxLimit:      float64(1000 + iter),
				ResetDuration: "1d",
				LastReset:     time.Now().UTC(),
				VirtualKeyID:  &vkID,
			})
		}(i)
		go func(iter int) {
			defer wg.Done()
			<-start
			errs <- store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
				if err := store.UpdateVirtualKey(ctx, &tables.TableVirtualKey{
					ID:       vkID,
					Name:     "PG VK Budget",
					Value:    *schemas.NewSecretVar("pg-vk-budget-value"),
					IsActive: schemas.Ptr(true),
				}, tx); err != nil {
					return err
				}
				return store.UpdateBudget(ctx, &tables.TableBudget{
					ID:            budgetID,
					MaxLimit:      float64(2000 + iter),
					ResetDuration: "1d",
					LastReset:     time.Now().UTC(),
					VirtualKeyID:  &vkID,
				}, tx)
			})
		}(i)
		go func(iter int) {
			defer wg.Done()
			<-start
			errs <- store.UpdateBudgetUsage(ctx, budgetID, float64(iter))
		}(i)

		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if isPostgresDeadlock(err) {
				t.Fatalf("virtual key budget mutation deadlocked on iteration %d: %v", i, err)
			}
			if err != nil && !errors.Is(err, ErrNotFound) && !isUniqueRace(err) && !isForeignKeyRace(err) {
				t.Fatalf("unexpected virtual key budget race error on iteration %d: %v", i, err)
			}
		}
	}
}

// installRoutingRuleDeadlockAmplifier widens the old routing-rule lock inversion window.
func installRoutingRuleDeadlockAmplifier(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("bifrost:test_sleep_after_routing_rule_update", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "routing_rules" {
			_ = tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT pg_sleep(0.05)").Error
		}
	}))
	require.NoError(t, db.Callback().Delete().After("gorm:delete").Register("bifrost:test_sleep_after_routing_target_delete", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "routing_targets" {
			_ = tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT pg_sleep(0.05)").Error
		}
	}))
}

// routingRuleFixture builds a routing rule with one deterministic target.
func routingRuleFixture(id string, priority int, provider string) *tables.TableRoutingRule {
	enabled := true
	model := "gpt-test"
	return &tables.TableRoutingRule{
		ID:            id,
		Name:          id,
		Enabled:       &enabled,
		CelExpression: "true",
		Scope:         "global",
		Priority:      priority,
		Targets: []tables.TableRoutingTarget{
			{Provider: &provider, Model: &model, Weight: 1.0},
		},
	}
}

// seedProviderGraph creates the shared provider/key/virtual-key graph used by deadlock tests.
func seedProviderGraph(ctx context.Context, store *RDBConfigStore) error {
	_ = store.DeleteProvider(ctx, "openai")
	_ = store.DeleteVirtualKey(ctx, "pg-vk")

	if err := store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai": {
			Keys: []schemas.Key{
				{ID: "pg-key-a", Name: "pg-openai-key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0},
				{ID: "pg-key-b", Name: "pg-openai-key-b", Value: *schemas.NewSecretVar("sk-b"), Weight: 1.0},
			},
		},
	}); err != nil {
		return err
	}
	if err := store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID:       "pg-vk",
		Name:     "PG VK",
		Value:    *schemas.NewSecretVar(fmt.Sprintf("pg-vk-value-%d", time.Now().UnixNano())),
		IsActive: schemas.Ptr(true),
	}); err != nil && !isUniqueRace(err) {
		return err
	}
	weight := 1.0
	return store.CreateVirtualKeyProviderConfig(ctx, &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "pg-vk",
		Provider:     "openai",
		Weight:       &weight,
		Keys: []tables.TableKey{
			{Name: "pg-openai-key-b"},
		},
	})
}

// seedVirtualKeyBudget creates one virtual key with one owned budget for deadlock tests.
func seedVirtualKeyBudget(ctx context.Context, t *testing.T, store *RDBConfigStore) (string, string) {
	t.Helper()
	vkID := "pg-vk-budget"
	budgetID := "pg-vk-budget-1d"
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID:       vkID,
		Name:     "PG VK Budget",
		Value:    *schemas.NewSecretVar("pg-vk-budget-value"),
		IsActive: schemas.Ptr(true),
	}))
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{
		ID:            budgetID,
		MaxLimit:      1000,
		ResetDuration: "1d",
		LastReset:     time.Now().UTC(),
		VirtualKeyID:  &vkID,
	}))
	return vkID, budgetID
}

// updateSeededProviderConfig updates the seeded virtual-key provider config association.
func updateSeededProviderConfig(ctx context.Context, store *RDBConfigStore) error {
	var pc tables.TableVirtualKeyProviderConfig
	if err := store.DB().WithContext(ctx).Where("virtual_key_id = ? AND provider = ?", "pg-vk", "openai").First(&pc).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	weight := 0.5
	pc.Weight = &weight
	pc.Keys = []tables.TableKey{{Name: "pg-openai-key-a"}}
	return store.UpdateVirtualKeyProviderConfig(ctx, &pc)
}

// isPostgresDeadlock reports whether an error is PostgreSQL deadlock SQLSTATE 40P01.
func isPostgresDeadlock(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE 40P01") || strings.Contains(strings.ToLower(msg), "deadlock detected")
}

// isUniqueRace reports whether an error is an expected unique-conflict race outcome.
func isUniqueRace(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique constraint")
}

// isForeignKeyRace reports whether an error is an expected foreign-key race outcome.
func isForeignKeyRace(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "foreign key") || strings.Contains(msg, "violates foreign key constraint")
}

// TestPostgresGrantRevocationCatchesConcurrentCodeExchange runs grant revocation and an
// authorization-code exchange for the same identity on two real connections, with the exchange
// fired while revocation is paused after its first statement. Whichever way the two interleave,
// the identity must end with no active refresh token: either the exchange finds its code already
// revoked, or the token it minted is seen and revoked by revocation's later statement.
func TestPostgresGrantRevocationCatchesConcurrentCodeExchange(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	require.NoError(t, store.DB().Create(&tables.TableOAuth2AuthorizeRequest{
		ID: "ar-race", ClientID: "c", RedirectURI: "http://127.0.0.1/cb", State: "s", Scope: "mcp",
		Resource: "https://bifrost.test/mcp", CodeChallenge: "ch", CodeChallengeMethod: "S256",
		Status: tables.OAuth2AuthorizeRequestStatusConsented, CodeHash: strPtr("code-race"),
		BfMode: "vk", BfSub: "vk-race", ExpiresAt: time.Now().Add(time.Minute), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}).Error)
	existing := makeRefreshToken("rt-existing", "ar-earlier", "c", "h-existing")
	existing.BfSub = "vk-race"
	require.NoError(t, store.DB().Create(existing).Error)

	// Pause revocation right after its first UPDATE and fire the exchange from another
	// connection during the pause. The exchange may block on a row lock revocation holds;
	// the pause is long enough for an unblocked exchange to commit before revocation resumes.
	exchangeDone := make(chan error, 1)
	var once sync.Once
	require.NoError(t, store.DB().Callback().Update().After("gorm:update").Register("test:pause_revocation", func(db *gorm.DB) {
		once.Do(func() {
			minted := makeRefreshToken("rt-minted", "ar-race", "c", "h-minted")
			minted.BfSub = "vk-race"
			go func() { exchangeDone <- store.ConsumeOAuth2AuthorizeRequest(ctx, "ar-race", minted) }()
			time.Sleep(500 * time.Millisecond)
		})
	}))
	t.Cleanup(func() { _ = store.DB().Callback().Update().Remove("test:pause_revocation") })

	_, err := store.RevokeOAuth2GrantsBySubject(ctx, "vk", "vk-race")
	require.NoError(t, err)

	var exchangeErr error
	select {
	case exchangeErr = <-exchangeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("code exchange did not finish after revocation committed")
	}

	var active int64
	require.NoError(t, store.DB().Model(&tables.TableOAuth2RefreshToken{}).
		Where("bf_mode = ? AND bf_sub = ? AND revoked_at IS NULL", "vk", "vk-race").Count(&active).Error)
	require.Zero(t, active, "no refresh token of the revoked identity may stay active (exchange error: %v)", exchangeErr)
	if exchangeErr != nil {
		require.True(t, errors.Is(exchangeErr, ErrNotFound), "the exchange can only fail because its code was revoked, got: %v", exchangeErr)
	}
}

// TestPostgresGrantRevocationCatchesConcurrentTokenRefresh runs grant revocation while a refresh
// rotation for the same identity is mid-transaction: the rotation has already locked the old token
// and is about to insert its replacement. However the two interleave, the identity must end with no
// active refresh token, so the replacement cannot outlive the revocation.
func TestPostgresGrantRevocationCatchesConcurrentTokenRefresh(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	current := makeRefreshToken("rt-current", "family-refresh", "c", "h-current")
	current.BfSub = "vk-refresh"
	require.NoError(t, store.DB().Create(current).Error)

	// Pause the rotation right after it revokes (and so locks) the old token, start revocation
	// on another connection during the pause, then let the rotation insert and commit.
	revokeDone := make(chan error, 1)
	var once sync.Once
	require.NoError(t, store.DB().Callback().Update().After("gorm:update").Register("test:pause_refresh", func(db *gorm.DB) {
		once.Do(func() {
			go func() { _, err := store.RevokeOAuth2GrantsBySubject(ctx, "vk", "vk-refresh"); revokeDone <- err }()
			time.Sleep(500 * time.Millisecond)
		})
	}))
	t.Cleanup(func() { _ = store.DB().Callback().Update().Remove("test:pause_refresh") })

	replacement := makeRefreshToken("rt-replacement", "family-refresh", "c", "h-replacement")
	replacement.BfSub = "vk-refresh"
	require.NoError(t, store.RotateOAuth2RefreshToken(ctx, "rt-current", replacement))

	select {
	case err := <-revokeDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("grant revocation did not finish after the refresh committed")
	}

	var active int64
	require.NoError(t, store.DB().Model(&tables.TableOAuth2RefreshToken{}).
		Where("bf_mode = ? AND bf_sub = ? AND revoked_at IS NULL", "vk", "vk-refresh").Count(&active).Error)
	require.Zero(t, active, "a token minted by a concurrent refresh must not outlive the revocation")
}

// Nodes creating the same datasheet override target at once all succeed and
// converge on one row, rather than one losing to the unique target index.
func TestPostgresDatasheetOverrideConcurrentCreateSameTarget(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		model := fmt.Sprintf("race-%02d", i)
		start := make(chan struct{})
		saved := make([]*tables.TableDatasheetOverride, 4)
		errs := make([]error, len(saved))
		var wg sync.WaitGroup
		for j := range saved {
			saved[j] = &tables.TableDatasheetOverride{
				ID: fmt.Sprintf("%s-%d", model, j), Provider: "openai", Model: model, Mode: "chat",
				PricingPatch: json.RawMessage(fmt.Sprintf(`{"context_length":%d}`, 1000+j)),
			}
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				<-start
				errs[j] = store.UpsertDatasheetOverride(ctx, saved[j])
			}(j)
		}
		close(start)
		wg.Wait()
		for j, err := range errs {
			require.NoError(t, err, "iteration %d writer %d", i, j)
		}
		for j := range saved {
			require.Equal(t, saved[0].ID, saved[j].ID, "every writer reports the one stored row's ID")
		}
	}

	rows, err := store.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 20)
}

// Concurrent saves for bedrock and bedrock_mantle carrying the same pricing
// claim: exactly one is stored, every other writer gets
// ErrDatasheetPricingClaimTaken, whichever connection commits first.
func TestPostgresDatasheetOverrideConcurrentPricingClaim(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		model := fmt.Sprintf("claim-%02d", i)
		claim := model + "|bedrock|chat"
		providers := []string{"bedrock", "bedrock_mantle", "bedrock", "bedrock_mantle"}
		start := make(chan struct{})
		errs := make([]error, len(providers))
		var wg sync.WaitGroup
		for j, provider := range providers {
			row := &tables.TableDatasheetOverride{
				ID: fmt.Sprintf("%s-%d", model, j), Provider: provider, Model: model, Mode: "chat", PricingClaim: &claim,
				PricingPatch: json.RawMessage(fmt.Sprintf(`{"input_cost_per_token":%d}`, j+1)),
			}
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				<-start
				errs[j] = store.UpsertDatasheetOverride(ctx, row)
			}(j)
		}
		close(start)
		wg.Wait()
		for j, err := range errs {
			if err != nil {
				require.ErrorIs(t, err, ErrDatasheetPricingClaimTaken, "iteration %d writer %d", i, j)
			}
		}
	}

	rows, err := store.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 20, "one stored override per folded pricing row")
}

// TestPostgresRelayDeleteAndKeyGrantSaveDoNotDeadlock races deleting a relay with saving a key that
// keeps its grant on it. The delete locks the relay and then its grant rows; the save must not
// re-insert the kept grant, which would wait on that relay lock while the delete waits on it.
func TestPostgresRelayDeleteAndKeyGrantSaveDoNotDeadlock(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	require.NoError(t, store.DB().Callback().Delete().After("gorm:delete").Register("bifrost:test_sleep_after_relay_grant_delete", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "governance_virtual_key_relay_grants" {
			_ = tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT pg_sleep(0.1)").Error
		}
	}))
	require.NoError(t, store.CreateRelay(ctx, testRelay("extra"), ""))

	for i := 0; i < 10; i++ {
		relayName := fmt.Sprintf("doomed-%02d", i)
		vkID := fmt.Sprintf("vk-relay-deadlock-%02d", i)
		require.NoError(t, store.CreateRelay(ctx, testRelay(relayName), ""))
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
			ID: vkID, Name: vkID, Value: *schemas.NewSecretVar("v-" + vkID), IsActive: schemas.Ptr(true),
			RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: vkID, RelayName: relayName, Routes: schemas.WhiteList{"*"}}},
		}))

		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- store.ReplaceVirtualKeyRelayGrants(ctx, vkID, []tables.TableVirtualKeyRelayGrant{{RelayName: relayName, Routes: schemas.WhiteList{"*"}}, {RelayName: "extra", Routes: schemas.WhiteList{"*"}}})
		}()
		go func() {
			defer wg.Done()
			// Lands while the save is between its grant delete and its inserts.
			time.Sleep(30 * time.Millisecond)
			errs <- store.DeleteRelay(ctx, relayName)
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if isPostgresDeadlock(err) {
				t.Fatalf("relay delete and key grant save deadlocked on iteration %d: %v", i, err)
			}
			// A delete that commits first refuses the save (relay not found, or its grant row cannot
			// be re-inserted); neither is a deadlock.
			if errors.Is(err, ErrInvalidRelayGrant) || (err != nil && strings.Contains(err.Error(), "SQLSTATE 23503")) {
				continue
			}
			require.NoError(t, err, "iteration %d", i)
		}
	}
}

// TestPostgresRelayRoutePruneAndKeyGrantSaveDoNotDeadlock races a relay edit that removes a route,
// which prunes it from grants under the relay lock, with saving a key that keeps a route-limited
// grant on that relay. Neither may deadlock, and the prune must not overwrite the saved routes.
func TestPostgresRelayRoutePruneAndKeyGrantSaveDoNotDeadlock(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	sleepOnGrants := func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "governance_virtual_key_relay_grants" {
			_ = tx.Session(&gorm.Session{NewDB: true}).Exec("SELECT pg_sleep(0.1)").Error
		}
	}
	require.NoError(t, store.DB().Callback().Delete().After("gorm:delete").Register("bifrost:test_sleep_after_relay_grant_prune_delete", sleepOnGrants))
	require.NoError(t, store.DB().Callback().Update().After("gorm:update").Register("bifrost:test_sleep_after_relay_grant_prune_update", sleepOnGrants))

	for i := 0; i < 10; i++ {
		relayName := fmt.Sprintf("pruned-%02d", i)
		vkID := fmt.Sprintf("vk-relay-prune-%02d", i)
		cfg := testRelay(relayName)
		cfg.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}, {Method: "POST", Path: "/extract"}}
		require.NoError(t, store.CreateRelay(ctx, cfg, ""))
		search, extract := cfg.Routes[0].ID, cfg.Routes[1].ID
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
			ID: vkID, Name: vkID, Value: *schemas.NewSecretVar("v-" + vkID), IsActive: schemas.Ptr(true),
			RelayConfigs: []tables.TableVirtualKeyRelayGrant{{VirtualKeyID: vkID, RelayName: relayName, Routes: schemas.WhiteList{search, extract}}},
		}))

		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- store.ReplaceVirtualKeyRelayGrants(ctx, vkID, []tables.TableVirtualKeyRelayGrant{{RelayName: relayName, Routes: schemas.WhiteList{"*"}}})
		}()
		go func() {
			defer wg.Done()
			// Lands after the save wrote its routes and before it commits.
			time.Sleep(150 * time.Millisecond)
			edit := testRelay(relayName)
			edit.Routes = []schemas.RelayRouteConfig{{ID: search, Method: "POST", Path: "/search"}}
			errs <- store.UpdateRelay(ctx, edit, "")
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if isPostgresDeadlock(err) {
				t.Fatalf("relay route prune and key grant save deadlocked on iteration %d: %v", i, err)
			}
			require.NoError(t, err, "iteration %d", i)
		}
		var grant tables.TableVirtualKeyRelayGrant
		require.NoError(t, store.DB().First(&grant, "virtual_key_id = ? AND relay_name = ?", vkID, relayName).Error)
		require.Equal(t, schemas.WhiteList{"*"}, grant.Routes, "iteration %d: the saved routes survive the prune", i)
	}
}

// TestIsRetryableTransactionError covers the typed Postgres codes and the flattened-text fallback.
func TestIsRetryableTransactionError(t *testing.T) {
	require.True(t, IsRetryableTransactionError(&pgconn.PgError{Code: "40P01"}))
	require.True(t, IsRetryableTransactionError(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "40001"})))
	require.True(t, IsRetryableTransactionError(errors.New("ERROR: deadlock detected (SQLSTATE 40P01)")))
	require.False(t, IsRetryableTransactionError(&pgconn.PgError{Code: "23505"}))
	require.False(t, IsRetryableTransactionError(errors.New("disk full")))
	require.False(t, IsRetryableTransactionError(nil))
}

// TestPostgresLockGovernanceLimitsHoldsEveryRow: the sync's up-front locks hold each listed budget and
// rate limit until commit, so no later statement in the sync takes one of them out of id order.
// Unknown ids are ignored, since the sync also lists rows it is about to create.
func TestPostgresLockGovernanceLimitsHoldsEveryRow(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	for _, id := range []string{"lock-b1", "lock-b2", "lock-b3"} {
		require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: id, MaxLimit: 10, ResetDuration: "1d"}))
	}
	requestMax := int64(5)
	requestDur := "1m"
	for _, id := range []string{"lock-r1", "lock-r2"} {
		require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{ID: id, RequestMaxLimit: &requestMax, RequestResetDuration: &requestDur}))
	}

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			if err := store.LockBudgetsForUpdate(ctx, []string{"lock-b3", "lock-b1", "missing", "lock-b2", "lock-b1"}, tx); err != nil {
				return err
			}
			if err := store.LockRateLimitsForUpdate(ctx, []string{"lock-r2", "lock-r1"}, tx); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	// Released exactly once, also when an assertion fails, so the open transaction never blocks cleanup.
	var releaseOnce sync.Once
	releaseTx := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseTx)
	select {
	case <-locked:
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("the transaction ended before it held the locks")
	}

	tryLock := func(table, id string) error {
		return store.DB().Transaction(func(tx *gorm.DB) error {
			var ids []string
			return tx.Raw("SELECT id FROM "+table+" WHERE id = ? FOR UPDATE NOWAIT", id).Scan(&ids).Error
		})
	}
	for _, id := range []string{"lock-b1", "lock-b2", "lock-b3"} {
		require.ErrorContains(t, tryLock("governance_budgets", id), "55P03", "budget %s is not locked", id)
	}
	for _, id := range []string{"lock-r1", "lock-r2"} {
		require.ErrorContains(t, tryLock("governance_rate_limits", id), "55P03", "rate limit %s is not locked", id)
	}
	releaseTx()
	require.NoError(t, <-done)
	require.NoError(t, tryLock("governance_budgets", "lock-b1"), "the lock outlived the transaction")
}

// TestPostgresSetBudgetOwnerKeepsSpend: moving a budget to another owner, or detaching it, writes only
// the owner columns, so its usage and window survive the move.
func TestPostgresSetBudgetOwnerKeepsSpend(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	lastReset := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	require.NoError(t, store.CreateTeam(ctx, &tables.TableTeam{ID: "owner-team", Name: "owner-team"}))
	require.NoError(t, store.CreateCustomer(ctx, &tables.TableCustomer{ID: "owner-customer", Name: "owner-customer"}))
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "moving", MaxLimit: 10, ResetDuration: "1d",
		CurrentUsage: 7, LastReset: lastReset, TeamID: bifrost.Ptr("owner-team")}))

	require.NoError(t, store.SetBudgetOwner(ctx, "moving", &tables.TableBudget{CustomerID: bifrost.Ptr("owner-customer")}))
	got, err := store.GetBudget(ctx, "moving")
	require.NoError(t, err)
	require.Nil(t, got.TeamID)
	require.Equal(t, "owner-customer", *got.CustomerID)
	require.EqualValues(t, 7, got.CurrentUsage)
	require.True(t, got.LastReset.Equal(lastReset))

	require.NoError(t, store.SetBudgetOwner(ctx, "moving", nil))
	got, err = store.GetBudget(ctx, "moving")
	require.NoError(t, err)
	require.Nil(t, got.CustomerID)
	require.EqualValues(t, 7, got.CurrentUsage)
	require.ErrorIs(t, store.SetBudgetOwner(ctx, "missing", nil), ErrNotFound)
}

// TestPostgresDetachLimitsBeforeOwnerDelete: limits detached from an owner survive its delete with their
// usage, and a limit detached from the owners being deleted stays linked to the others: another team, a
// model config that stays, a provider.
func TestPostgresDetachLimitsBeforeOwnerDelete(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	requestMax, requestDur := int64(5), "1m"
	require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{ID: "shared-rl", RequestMaxLimit: &requestMax, RequestResetDuration: &requestDur, RequestCurrentUsage: 3}))
	require.NoError(t, store.CreateTeam(ctx, &tables.TableTeam{ID: "doomed", Name: "doomed", RateLimitID: bifrost.Ptr("shared-rl")}))
	require.NoError(t, store.CreateTeam(ctx, &tables.TableTeam{ID: "kept", Name: "kept", RateLimitID: bifrost.Ptr("shared-rl")}))
	require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{ID: "other-rl", RequestMaxLimit: &requestMax, RequestResetDuration: &requestDur}))
	require.NoError(t, store.CreateTeam(ctx, &tables.TableTeam{ID: "also-listed", Name: "also-listed", RateLimitID: bifrost.Ptr("other-rl")}))
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "rescued", MaxLimit: 10, ResetDuration: "1d", CurrentUsage: 7, TeamID: bifrost.Ptr("doomed")}))
	require.NoError(t, store.DB().Create(&tables.TableModelConfig{ID: "mc-doomed", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeGlobal, BudgetID: bifrost.Ptr("rescued")}).Error)
	require.NoError(t, store.DB().Create(&tables.TableModelConfig{ID: "mc-kept", ModelName: "gpt-4o-mini", Scope: tables.ModelConfigScopeGlobal, BudgetID: bifrost.Ptr("rescued")}).Error)
	require.NoError(t, store.DB().Create(&tables.TableProvider{Name: "provider-kept", BudgetID: bifrost.Ptr("rescued")}).Error)

	require.NoError(t, store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := store.DetachBudgets(ctx, []string{"rescued"}, []string{"mc-doomed"}, tx); err != nil {
			return err
		}
		// also-listed is an owner being cleared, but its rate limit is not one being detached.
		if err := store.DetachRateLimits(ctx, []string{"shared-rl"}, &tables.TableTeam{}, []string{"doomed", "also-listed"}, tx); err != nil {
			return err
		}
		return store.DeleteTeam(ctx, "doomed", tx)
	}))
	for id, want := range map[string]*string{"mc-doomed": nil, "mc-kept": bifrost.Ptr("rescued")} {
		var mc tables.TableModelConfig
		require.NoError(t, store.DB().First(&mc, "id = ?", id).Error)
		require.Equal(t, want, mc.BudgetID, "model config %s", id)
	}
	var provider tables.TableProvider
	require.NoError(t, store.DB().First(&provider, "name = ?", "provider-kept").Error)
	require.NotNil(t, provider.BudgetID, "the provider that stays lost its budget link")
	alsoListed, err := store.GetTeam(ctx, "also-listed")
	require.NoError(t, err)
	require.NotNil(t, alsoListed.RateLimitID)
	require.Equal(t, "other-rl", *alsoListed.RateLimitID)
	budget, err := store.GetBudget(ctx, "rescued")
	require.NoError(t, err)
	require.Nil(t, budget.TeamID)
	require.EqualValues(t, 7, budget.CurrentUsage)
	rl, err := store.GetRateLimit(ctx, "shared-rl")
	require.NoError(t, err)
	require.EqualValues(t, 3, rl.RequestCurrentUsage)
	kept, err := store.GetTeam(ctx, "kept")
	require.NoError(t, err)
	require.NotNil(t, kept.RateLimitID)
	require.Equal(t, "shared-rl", *kept.RateLimitID)
}

// TestPostgresAdoptCalendarAlignmentIsForwardOnly: adoption moves an open window onto the calendar
// boundary with its usage, never moves a boundary back, and judges each rate limit counter on its own.
func TestPostgresAdoptCalendarAlignmentIsForwardOnly(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	// A fixed mid-month instant, so the result never depends on when the test runs.
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	boundary := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	before, after := boundary.AddDate(0, 0, -10), boundary.Add(now.Sub(boundary)/2)
	month, rolling := "1M", "60d"
	tokenMax, requestMax := int64(1000), int64(1000)
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "stale", MaxLimit: 10, ResetDuration: month, CurrentUsage: 7, LastReset: before}))
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "current", MaxLimit: 10, ResetDuration: month, CurrentUsage: 7, LastReset: after}))
	require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{ID: "mixed", TokenMaxLimit: &tokenMax, TokenResetDuration: &month,
		TokenLastReset: before, TokenCurrentUsage: 50, RequestMaxLimit: &requestMax, RequestResetDuration: &rolling, RequestLastReset: before, RequestCurrentUsage: 9}))

	moved, err := store.AdoptBudgetCalendarAlignment(ctx, "stale", now)
	require.NoError(t, err)
	require.True(t, moved)
	moved, err = store.AdoptBudgetCalendarAlignment(ctx, "current", now)
	require.NoError(t, err)
	require.False(t, moved, "a boundary moved back")
	moved, err = store.AdoptRateLimitCalendarAlignment(ctx, "mixed", now)
	require.NoError(t, err)
	require.True(t, moved)

	stale, err := store.GetBudget(ctx, "stale")
	require.NoError(t, err)
	require.True(t, stale.LastReset.Equal(boundary), "last_reset %s, want %s", stale.LastReset, boundary)
	require.EqualValues(t, 7, stale.CurrentUsage)
	current, err := store.GetBudget(ctx, "current")
	require.NoError(t, err)
	require.True(t, current.LastReset.Equal(after))
	rl, err := store.GetRateLimit(ctx, "mixed")
	require.NoError(t, err)
	require.True(t, rl.TokenLastReset.Equal(boundary))
	require.True(t, rl.RequestLastReset.Equal(before), "a rolling counter was moved")
	require.EqualValues(t, 50, rl.TokenCurrentUsage)
	require.EqualValues(t, 9, rl.RequestCurrentUsage)

	// A boundary another writer already moved past is left alone.
	later := boundary.Add(time.Minute)
	require.NoError(t, store.DB().Model(&tables.TableBudget{}).Where("id = ?", "stale").UpdateColumn("last_reset", later).Error)
	moved, err = store.AdoptBudgetCalendarAlignment(ctx, "stale", now)
	require.NoError(t, err)
	require.False(t, moved)
	stale, err = store.GetBudget(ctx, "stale")
	require.NoError(t, err)
	require.True(t, stale.LastReset.Equal(later))
}
