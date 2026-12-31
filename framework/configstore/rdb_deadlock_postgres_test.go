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
	"gorm.io/gorm/clause"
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

// A start on config.json and a save of a limit on a provider take the provider's row before any limit, so neither holds
// what the other waits for: while a save has the provider's row, LockScopeLimits waits without a lock on the limits.
func TestPostgresLockScopeLimitsTakesProvidersFirst(t *testing.T) {
	store := setupPostgresDeadlockStore(t)
	ctx := context.Background()
	require.NoError(t, store.DB().Create(&tables.TableProvider{Name: "openai"}).Error)
	provider, limit := "openai", tables.TableLimit{ID: "l", Scope: tables.ModelConfigScopeGlobal, Model: "*"}
	limit.Provider = &provider
	require.NoError(t, store.DB().Create(&limit).Error)

	save := store.DB().Begin()
	require.NoError(t, save.Error)
	defer save.Rollback()
	var held tables.TableProvider
	require.NoError(t, dbForUpdate(save).First(&held, "name = ?", provider).Error)
	done := make(chan error, 1)
	go func() {
		done <- store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
			limits, err := LockScopeLimits(ctx, tx, nil, tables.ModelConfigScopeGlobal)
			if err == nil && len(limits) != 1 {
				err = fmt.Errorf("read %d limits, want 1", len(limits))
			}
			return err
		})
	}()
	require.Eventually(t, func() bool {
		var waiting int64
		require.NoError(t, store.DB().Table("pg_stat_activity").Where("datname = current_database() AND wait_event_type = 'Lock'").Count(&waiting).Error)
		return waiting > 0
	}, 10*time.Second, 10*time.Millisecond, "the start does not wait for the save")
	require.NoError(t, save.Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).First(&tables.TableLimit{}, "id = ?", "l").Error, "the start holds the limit while it waits")
	require.NoError(t, save.Commit().Error)
	require.NoError(t, <-done)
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

// TestIsRefusedRow covers what the row is to blame for, typed and as text, and errors that say nothing of it.
func TestIsRefusedRow(t *testing.T) {
	for _, err := range []error{
		ErrAlreadyExists,
		fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "23505"}), // a unique index
		&pgconn.PgError{Code: "23503"},                            // a foreign key
		&pgconn.PgError{Code: "22001"},                            // too long for its column
		errors.New("UNIQUE constraint failed: teams.name"),
	} {
		require.True(t, IsRefusedRow(err), err)
	}
	for _, err := range []error{nil, ErrNotFound, &pgconn.PgError{Code: "40P01"}, &pgconn.PgError{Code: "42P01"}, errors.New("disk full")} {
		require.False(t, IsRefusedRow(err), "%v", err)
	}
}

// TestLockRowsInIDOrder checks that a nil tx, which a mock store's transactions are, and an empty id list lock nothing, and
// that otherwise every listed row is held until the transaction ends, one listed twice and one that does not exist included.
func TestLockRowsInIDOrder(t *testing.T) {
	ctx, teams := t.Context(), tables.TableTeam{}.TableName()
	require.NoError(t, LockRowsInIDOrder(ctx, nil, teams, []string{"t"}))
	store := setupPostgresDeadlockStore(t)
	require.NoError(t, LockRowsInIDOrder(ctx, store.DB(), teams, nil))
	for _, id := range []string{"lock-1", "lock-2", "lock-3"} {
		require.NoError(t, store.CreateTeam(ctx, &tables.TableTeam{ID: id, Name: id}))
	}
	tryLock := func(id string) error {
		return store.DB().Transaction(func(tx *gorm.DB) error {
			var ids []string
			return tx.Model(&tables.TableTeam{}).Clauses(clause.Locking{Strength: "UPDATE", Options: "NOWAIT"}).Where("id = ?", id).Pluck("id", &ids).Error
		})
	}
	require.NoError(t, store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := LockRowsInIDOrder(ctx, tx, teams, []string{"lock-3", "lock-1", "missing", "lock-1"}); err != nil {
			return err
		}
		require.ErrorContains(t, tryLock("lock-1"), "55P03")
		require.ErrorContains(t, tryLock("lock-3"), "55P03")
		require.NoError(t, tryLock("lock-2"), "a row that is not listed is free")
		return nil
	}))
	require.NoError(t, tryLock("lock-1"), "the lock outlived the transaction")
}
