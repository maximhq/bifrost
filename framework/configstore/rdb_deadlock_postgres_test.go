package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

		go func() {
			defer wg.Done()
			<-start
			errs <- store.UpdateProvider(ctx, "openai", ProviderConfig{})
		}()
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

// seedProviderGraph creates the shared provider/key/virtual-key graph used by deadlock tests.
func seedProviderGraph(ctx context.Context, store *RDBConfigStore) error {
	_ = store.DeleteProvider(ctx, "openai")
	_ = store.DeleteVirtualKey(ctx, "pg-vk")

	if err := store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai": {},
	}, map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "pg-key-a", Name: "pg-openai-key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0},
			{ID: "pg-key-b", Name: "pg-openai-key-b", Value: *schemas.NewSecretVar("sk-b"), Weight: 1.0},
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

// waitForPostgresLockWaiter waits until another backend in this database is waiting on a lock
// (a row lock or an advisory lock), polling pg_stat_activity on a connection of its own, and fails
// the test when none is after timeout.
func waitForPostgresLockWaiter(t *testing.T, store *RDBConfigStore, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var waiting int64
		require.NoError(t, store.DB().Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()").Scan(&waiting).Error)
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend was waiting on a lock after %s", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPostgresSignOutCatchesConcurrentTokenRefresh checks that a sign-out holds the subject lock a
// refresh takes, so a token minted by a refresh racing the sign-out is revoked with its family.
func TestPostgresSignOutCatchesConcurrentTokenRefresh(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()

	current := makeRefreshToken("rt-signout-current", "family-signout", "c", "h-signout-current")
	current.BfSub = "vk-signout"
	require.NoError(t, store.DB().Create(current).Error)

	revokeDone := make(chan error, 1)
	var once sync.Once
	require.NoError(t, store.DB().Callback().Update().After("gorm:update").Register("test:pause_signout_refresh", func(db *gorm.DB) {
		once.Do(func() {
			go func() { _, err := store.RevokeOAuth2RefreshTokensByFamilyID(ctx, "family-signout"); revokeDone <- err }()
			// The rotation stays paused until the sign-out is blocked on a lock the rotation holds,
			// so the sign-out provably overlaps the refresh rather than running after its commit.
			waitForPostgresLockWaiter(t, store, 10*time.Second)
		})
	}))
	t.Cleanup(func() { _ = store.DB().Callback().Update().Remove("test:pause_signout_refresh") })

	replacement := makeRefreshToken("rt-signout-replacement", "family-signout", "c", "h-signout-replacement")
	replacement.BfSub = "vk-signout"
	require.NoError(t, store.RotateOAuth2RefreshToken(ctx, "rt-signout-current", replacement))

	select {
	case err := <-revokeDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("sign-out did not finish after the refresh committed")
	}
	active, err := store.OAuth2RefreshTokenFamilyActive(ctx, "family-signout")
	require.NoError(t, err)
	require.False(t, active, "a token minted by a concurrent refresh must not outlive the sign-out")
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

// TestLockRowsInIDOrderNoOps: a nil tx (the mock store's transactions) and an empty id list lock nothing.
func TestLockRowsInIDOrderNoOps(t *testing.T) {
	locked, err := LockRowsInIDOrder(context.Background(), nil, tables.TableBudget{}.TableName(), []string{"b"}, LockForUpdate, nil)
	require.NoError(t, err)
	require.Nil(t, locked)
	store := setupPostgresDeadlockStore(t)
	locked, err = LockRowsInIDOrder(context.Background(), store.DB(), tables.TableBudget{}.TableName(), nil, LockForUpdate, nil)
	require.NoError(t, err)
	require.Nil(t, locked)
}

// TestPostgresLockGovernanceLimitsHoldsEveryRow: LockRowsInIDOrder holds each listed budget and rate
// limit until commit, so no later statement in the sync takes one of them out of id order. Unknown ids
// are ignored, since the sync also lists rows it is about to create, and duplicates are locked once.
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
			budgets, err := LockRowsInIDOrder(ctx, tx, tables.TableBudget{}.TableName(), []string{"lock-b3", "lock-b1", "missing", "lock-b2", "lock-b1"}, LockForUpdate, nil)
			if err != nil {
				return err
			}
			if !slices.Equal(budgets, []string{"lock-b1", "lock-b2", "lock-b3"}) {
				return fmt.Errorf("locked budgets %v, want them once each in id order", budgets)
			}
			if _, err := LockRowsInIDOrder(ctx, tx, tables.TableRateLimit{}.TableName(), []string{"lock-r2", "lock-r1"}, LockForUpdate, nil); err != nil {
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

// RunInSavepoint keeps the outer transaction usable when fn's statement fails on Postgres, and keeps
// fn's writes when it succeeds.
func TestPostgresRunInSavepointKeepsTheTransactionUsable(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	tx := store.DB().Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()

	err := RunInSavepoint(ctx, tx, "test_guard", func() error {
		return tx.Exec("SELECT * FROM no_such_table").Error
	})
	require.Error(t, err)
	require.NoError(t, tx.Exec("SELECT 1").Error, "the failed statement aborted the outer transaction")

	require.NoError(t, RunInSavepoint(ctx, tx, "test_guard", func() error {
		return tx.Create(&tables.TableRateLimit{ID: "rl-savepoint", RequestMaxLimit: bifrost.Ptr(int64(1)), RequestResetDuration: bifrost.Ptr("1m")}).Error
	}))
	var n int64
	require.NoError(t, tx.Model(&tables.TableRateLimit{}).Where("id = ?", "rl-savepoint").Count(&n).Error)
	require.Equal(t, int64(1), n)
}

// seedCalendarLimits writes budgets and rate limits straight to the table, bypassing the save hooks that
// would stamp their own last_reset and created_at.
func seedCalendarLimits(t *testing.T, db *gorm.DB, budgets []tables.TableBudget, rateLimits []tables.TableRateLimit) {
	t.Helper()
	raw := db.Session(&gorm.Session{SkipHooks: true})
	if len(budgets) > 0 {
		require.NoError(t, raw.CreateInBatches(budgets, 200).Error)
	}
	if len(rateLimits) > 0 {
		require.NoError(t, raw.CreateInBatches(rateLimits, 200).Error)
	}
}

// calendarLimitFixtures is a spread of windows for re-anchoring: open, overdue, already current, sub-day,
// a finite override, and rate limits whose counters adopt or decline independently.
func calendarLimitFixtures() ([]tables.TableBudget, []tables.TableRateLimit) {
	nov16 := time.Date(2026, time.November, 16, 0, 0, 0, 0, time.UTC)
	nov20 := time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
	dec3 := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	dec13 := time.Date(2026, time.December, 13, 12, 0, 0, 0, time.UTC)
	dec17 := time.Date(2026, time.December, 17, 9, 0, 0, 0, time.UTC)
	budget := func(id, duration string, lastReset time.Time) tables.TableBudget {
		return tables.TableBudget{ID: id, MaxLimit: 100, CurrentUsage: 7, ResetDuration: duration, LastReset: lastReset, CreatedAt: lastReset, UpdatedAt: lastReset}
	}
	override := budget("override", "1M", nov20)
	override.OverrideAmount, override.OverrideMode, override.OverrideCyclesTotal, override.OverrideCyclesRemaining = 50, tables.BudgetOverrideModeCycles, 2, 2
	override.OverrideAnchorReset = &nov20
	budgets := []tables.TableBudget{budget("open", "1M", nov20), budget("overdue", "1M", nov16), budget("current", "1M", dec3), budget("hourly", "1h", dec17), override}
	month, week, day := "1M", "1w", "1d"
	rateLimit := func(id string, created, token, request time.Time, requestDuration *string) tables.TableRateLimit {
		return tables.TableRateLimit{ID: id, TokenResetDuration: &month, TokenLastReset: token, TokenCurrentUsage: 9,
			RequestResetDuration: requestDuration, RequestLastReset: request, RequestCurrentUsage: 3, CreatedAt: created, UpdatedAt: created}
	}
	nov16Noon := nov16.Add(12 * time.Hour)
	rateLimits := []tables.TableRateLimit{
		rateLimit("both", nov20, nov20, dec13, &week),
		rateLimit("token-overdue", nov16Noon, nov16Noon, time.Date(2026, time.December, 16, 12, 0, 0, 0, time.UTC), &day),
		rateLimit("request-overdue", nov20, nov20, time.Date(2026, time.December, 15, 12, 0, 0, 0, time.UTC), &day),
		rateLimit("neither", dec3, dec3, dec17, &day),
	}
	return budgets, rateLimits
}

// TestCalendarAdoptionMovesOnlyOpenWindows: each open window with a calendar boundary moves forward onto it
// keeping its usage, on Postgres and SQLite alike; one that already ended, is already current or has a
// sub-day duration keeps its last reset. A rate limit's counters are decided apart.
func TestCalendarAdoptionMovesOnlyOpenWindows(t *testing.T) {
	now := time.Date(2026, time.December, 17, 11, 0, 0, 0, time.UTC)
	month := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	week := time.Date(2026, time.December, 14, 0, 0, 0, 0, time.UTC)
	day := time.Date(2026, time.December, 17, 0, 0, 0, 0, time.UTC)
	run := func(t *testing.T, db *gorm.DB) {
		budgets, rateLimits := calendarLimitFixtures()
		seedCalendarLimits(t, db, budgets, rateLimits)
		var budgetIDs, rateLimitIDs []string
		for _, b := range budgets {
			budgetIDs = append(budgetIDs, b.ID)
		}
		for _, rl := range rateLimits {
			rateLimitIDs = append(rateLimitIDs, rl.ID)
		}
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			moved, err := AdoptBudgetCalendarAlignment(context.Background(), tx, budgetIDs, nil, now)
			require.NoError(t, err)
			require.Equal(t, 2, moved, "the open and override budgets")
			moved, err = AdoptRateLimitCalendarAlignment(context.Background(), tx, rateLimitIDs, nil, now)
			require.NoError(t, err)
			require.Equal(t, 3, moved, "every rate limit but neither")
			return nil
		}))
		movedBudgets := map[string]time.Time{"open": month, "override": month}
		for _, before := range budgets {
			var got tables.TableBudget
			require.NoError(t, db.First(&got, "id = ?", before.ID).Error)
			want, ok := movedBudgets[before.ID]
			if !ok {
				want = before.LastReset
			}
			require.True(t, got.LastReset.Equal(want), "budget %s: last_reset %s, want %s", before.ID, got.LastReset, want)
			require.EqualValues(t, 7, got.CurrentUsage, "budget %s", before.ID)
		}
		movedRateLimits := map[string]struct{ token, request time.Time }{
			"both": {month, week}, "token-overdue": {request: day}, "request-overdue": {token: month},
		}
		for _, before := range rateLimits {
			var got tables.TableRateLimit
			require.NoError(t, db.First(&got, "id = ?", before.ID).Error)
			want := movedRateLimits[before.ID]
			if want.token.IsZero() {
				want.token = before.TokenLastReset
			}
			if want.request.IsZero() {
				want.request = before.RequestLastReset
			}
			require.True(t, got.TokenLastReset.Equal(want.token), "rate limit %s: token_last_reset %s, want %s", before.ID, got.TokenLastReset, want.token)
			require.True(t, got.RequestLastReset.Equal(want.request), "rate limit %s: request_last_reset %s, want %s", before.ID, got.RequestLastReset, want.request)
			require.EqualValues(t, 9, got.TokenCurrentUsage, "rate limit %s", before.ID)
			require.EqualValues(t, 3, got.RequestCurrentUsage, "rate limit %s", before.ID)
		}
	}
	t.Run("postgres", func(t *testing.T) { run(t, setupPostgresDeadlockStore(t).DB()) })
	t.Run("sqlite", func(t *testing.T) {
		db := freshSQLiteDB(t)
		require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))
		run(t, db)
	})
}

// TestCalendarAdoptionJudgesAWindowByItsPreviousDuration: a window whose duration the same write changed is open
// or ended by the duration it had before, and moves onto the later of that duration's boundary and its own, on
// Postgres and SQLite alike. A counter that had no duration before is judged by its own.
func TestCalendarAdoptionJudgesAWindowByItsPreviousDuration(t *testing.T) {
	now := time.Date(2026, time.December, 17, 11, 0, 0, 0, time.UTC)
	month := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	week := time.Date(2026, time.December, 14, 0, 0, 0, 0, time.UTC)
	nov20 := time.Date(2026, time.November, 20, 0, 0, 0, 0, time.UTC)
	nov28 := time.Date(2026, time.November, 28, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name             string
		previous, stored string
		opened, want     time.Time
	}{
		{"open month to week", "1M", "1w", nov20, week},
		{"open month to hour", "1M", "1h", nov20, month},
		{"ended week to month", "1w", "1M", nov28, nov28},
		{"new duration", "", "1M", nov20, month},
	} {
		run := func(t *testing.T, db *gorm.DB) {
			budget := tables.TableBudget{ID: "b", MaxLimit: 100, CurrentUsage: 7, ResetDuration: tc.stored, LastReset: tc.opened, CreatedAt: tc.opened, UpdatedAt: tc.opened}
			rateLimit := tables.TableRateLimit{ID: "rl", TokenResetDuration: &tc.stored, TokenLastReset: tc.opened, TokenCurrentUsage: 7,
				RequestResetDuration: &tc.stored, RequestLastReset: tc.opened, RequestCurrentUsage: 7, CreatedAt: tc.opened, UpdatedAt: tc.opened}
			before, beforeRateLimit := budget, rateLimit
			before.ResetDuration, beforeRateLimit.TokenResetDuration, beforeRateLimit.RequestResetDuration = tc.previous, &tc.previous, &tc.previous
			if tc.previous == "" {
				before.ResetDuration, beforeRateLimit.TokenResetDuration, beforeRateLimit.RequestResetDuration = tc.stored, nil, nil
			}
			seedCalendarLimits(t, db, []tables.TableBudget{before}, []tables.TableRateLimit{beforeRateLimit})
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				budgets, rateLimits, err := GetLimitWindowSettings(context.Background(), tx, []string{"b", "missing"}, []string{"rl", "missing"})
				require.NoError(t, err)
				require.Len(t, budgets, 1)
				require.Len(t, rateLimits, 1)
				require.NoError(t, tx.Model(&tables.TableBudget{}).Where("id = ?", "b").UpdateColumn("reset_duration", tc.stored).Error)
				require.NoError(t, tx.Model(&tables.TableRateLimit{}).Where("id = ?", "rl").
					UpdateColumns(map[string]any{"token_reset_duration": tc.stored, "request_reset_duration": tc.stored}).Error)
				_, err = AdoptBudgetCalendarAlignment(context.Background(), tx, []string{"b"}, budgets, now)
				require.NoError(t, err)
				_, err = AdoptRateLimitCalendarAlignment(context.Background(), tx, []string{"rl"}, rateLimits, now)
				return err
			}))
			var b tables.TableBudget
			require.NoError(t, db.First(&b, "id = ?", "b").Error)
			require.True(t, b.LastReset.Equal(tc.want), "budget: last_reset %s, want %s", b.LastReset, tc.want)
			require.EqualValues(t, 7, b.CurrentUsage)
			var rl tables.TableRateLimit
			require.NoError(t, db.First(&rl, "id = ?", "rl").Error)
			require.True(t, rl.TokenLastReset.Equal(tc.want), "token_last_reset %s, want %s", rl.TokenLastReset, tc.want)
			require.True(t, rl.RequestLastReset.Equal(tc.want), "request_last_reset %s, want %s", rl.RequestLastReset, tc.want)
			require.EqualValues(t, 7, rl.TokenCurrentUsage)
			require.EqualValues(t, 7, rl.RequestCurrentUsage)
		}
		t.Run(tc.name+"/postgres", func(t *testing.T) { run(t, setupPostgresDeadlockStore(t).DB()) })
		t.Run(tc.name+"/sqlite", func(t *testing.T) {
			db := freshSQLiteDB(t)
			require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))
			run(t, db)
		})
	}
}

// TestCalendarAdoptionAcrossChunks: more than one chunk of budgets and rate limits are all re-anchored, on
// Postgres and SQLite.
func TestCalendarAdoptionAcrossChunks(t *testing.T) {
	const n = 2*calendarAlignmentChunk + 1
	// A fixed clock early in the month, so a window opened just before the boundary is still inside its
	// rolling month on every date the test runs.
	now := time.Date(2026, time.March, 3, 12, 0, 0, 0, time.UTC)
	boundary := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	opened := boundary.Add(-time.Minute)
	month := "1M"
	run := func(t *testing.T, db *gorm.DB) {
		budgets := make([]tables.TableBudget, n)
		rateLimits := make([]tables.TableRateLimit, n)
		ids := make([]string, n)
		for i := range n {
			ids[i] = fmt.Sprintf("chunk-%04d", i)
			budgets[i] = tables.TableBudget{ID: ids[i], MaxLimit: 100, CurrentUsage: 7, ResetDuration: month, LastReset: opened, CreatedAt: opened, UpdatedAt: opened}
			rateLimits[i] = tables.TableRateLimit{ID: ids[i], TokenResetDuration: &month, TokenLastReset: opened, TokenCurrentUsage: 9, RequestLastReset: opened, CreatedAt: opened, UpdatedAt: opened}
		}
		seedCalendarLimits(t, db, budgets, rateLimits)
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			moved, err := AdoptBudgetCalendarAlignment(context.Background(), tx, ids, nil, now)
			require.NoError(t, err)
			require.Equal(t, n, moved)
			moved, err = AdoptRateLimitCalendarAlignment(context.Background(), tx, ids, nil, now)
			require.NoError(t, err)
			require.Equal(t, n, moved)
			return nil
		}))
		var stale int64
		require.NoError(t, db.Model(&tables.TableBudget{}).Where("id LIKE 'chunk-%' AND (last_reset <> ? OR current_usage <> 7)", boundary).Count(&stale).Error)
		require.Zero(t, stale, "budgets not re-anchored keeping usage")
		require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("id LIKE 'chunk-%' AND (token_last_reset <> ? OR token_current_usage <> 9)", boundary).Count(&stale).Error)
		require.Zero(t, stale, "rate limits not re-anchored keeping usage")
		// The first row of each full chunk and the final row of the short one.
		for _, id := range []string{ids[0], ids[calendarAlignmentChunk], ids[n-1]} {
			var budget tables.TableBudget
			require.NoError(t, db.First(&budget, "id = ?", id).Error)
			require.True(t, budget.LastReset.Equal(boundary), "budget %s: last_reset %s", id, budget.LastReset)
			var rateLimit tables.TableRateLimit
			require.NoError(t, db.First(&rateLimit, "id = ?", id).Error)
			require.True(t, rateLimit.TokenLastReset.Equal(boundary), "rate limit %s: token_last_reset %s", id, rateLimit.TokenLastReset)
		}
	}
	t.Run("postgres", func(t *testing.T) { run(t, setupPostgresDeadlockStore(t).DB()) })
	t.Run("sqlite", func(t *testing.T) {
		db := freshSQLiteDB(t)
		require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))
		run(t, db)
	})
}

// TestSQLiteCalendarAdoptionMovesWindowJustBeforeBoundary: a window opened 100µs before the calendar
// boundary is still re-anchored on SQLite. julianday() rounds to milliseconds, so a SQL guard on it saw the
// two instants as equal and kept the old window.
func TestSQLiteCalendarAdoptionMovesWindowJustBeforeBoundary(t *testing.T) {
	db := freshSQLiteDB(t)
	require.NoError(t, triggerMigrations(context.Background(), db, testMigrationLogger))
	boundary := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.March, 3, 12, 0, 0, 0, time.UTC)
	opened := boundary.Add(-100 * time.Microsecond)
	month := "1M"
	seedCalendarLimits(t, db,
		[]tables.TableBudget{{ID: "edge", MaxLimit: 100, CurrentUsage: 7, ResetDuration: month, LastReset: opened, CreatedAt: opened, UpdatedAt: opened}},
		[]tables.TableRateLimit{{ID: "edge", TokenResetDuration: &month, TokenLastReset: opened, RequestResetDuration: &month, RequestLastReset: opened, CreatedAt: opened, UpdatedAt: opened}})
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		moved, err := AdoptBudgetCalendarAlignment(context.Background(), tx, []string{"edge"}, nil, now)
		require.NoError(t, err)
		require.Equal(t, 1, moved, "the budget window was not moved")
		moved, err = AdoptRateLimitCalendarAlignment(context.Background(), tx, []string{"edge"}, nil, now)
		require.NoError(t, err)
		require.Equal(t, 1, moved, "the rate limit windows were not moved")
		return nil
	}))
	var budget tables.TableBudget
	require.NoError(t, db.First(&budget, "id = ?", "edge").Error)
	require.True(t, budget.LastReset.Equal(boundary), "last_reset %s", budget.LastReset)
	var rateLimit tables.TableRateLimit
	require.NoError(t, db.First(&rateLimit, "id = ?", "edge").Error)
	require.True(t, rateLimit.TokenLastReset.Equal(boundary), "token_last_reset %s", rateLimit.TokenLastReset)
	require.True(t, rateLimit.RequestLastReset.Equal(boundary), "request_last_reset %s", rateLimit.RequestLastReset)
}

// TestPostgresCalendarAdoptionReadLocksInIDOrder: the adoption's locking read carries the ORDER BY that
// LockRowsInIDOrder uses. gorm's Order dropped the clause.Expr it used to be given, so no ORDER BY was sent.
func TestPostgresCalendarAdoptionReadLocksInIDOrder(t *testing.T) {
	db := setupPostgresDeadlockStore(t).DB()
	var reads []string
	var mu sync.Mutex
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:record_adoption_read", func(tx *gorm.DB) {
		if sql := tx.Statement.SQL.String(); strings.Contains(sql, "FOR UPDATE") {
			mu.Lock()
			reads = append(reads, sql)
			mu.Unlock()
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:record_adoption_read") })
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if _, err := AdoptBudgetCalendarAlignment(context.Background(), tx, []string{"a", "b"}, nil, time.Now()); err != nil {
			return err
		}
		_, err := AdoptRateLimitCalendarAlignment(context.Background(), tx, []string{"a", "b"}, nil, time.Now())
		return err
	}))
	require.Len(t, reads, 2)
	for _, sql := range reads {
		require.Contains(t, sql, `ORDER BY id COLLATE "C"`)
	}
}

// TestCalendarAdoptionNilTxNoOps: the mock store's transactions are nil, and the calendar pass reads and
// writes nothing through them.
func TestCalendarAdoptionNilTxNoOps(t *testing.T) {
	ctx := context.Background()
	budgets, rateLimits, err := GetLimitCalendarAlignment(ctx, nil, []string{"b"}, []string{"r"})
	require.NoError(t, err)
	require.Nil(t, budgets)
	require.Nil(t, rateLimits)
	moved, err := AdoptBudgetCalendarAlignment(ctx, nil, []string{"b"}, nil, time.Now())
	require.NoError(t, err)
	require.Zero(t, moved)
	moved, err = AdoptRateLimitCalendarAlignment(ctx, nil, []string{"r"}, nil, time.Now())
	require.NoError(t, err)
	require.Zero(t, moved)
}
