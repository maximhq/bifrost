package configstore

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/stretchr/testify/require"
)

func createPushFixtureAgent(t *testing.T, store *RDBConfigStore) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(context.Background(), &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://example.com", Enabled: true, CreatedAt: now, UpdatedAt: now}))
}

func TestAgentPushConfigCRUD(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	config := &schemas.AgentPushConfig{
		AgentName:        "fixture",
		TaskID:           "task-1",
		ConfigID:         "cfg-1",
		Tenant:           "downstream-tenant",
		URL:              "https://client.example/callback",
		Token:            &schemas.SecretVar{Val: "client-token", SecretType: schemas.SecretTypePlainText},
		AuthScheme:       "Bearer",
		AuthCredentials:  &schemas.SecretVar{Val: "client-credential", SecretType: schemas.SecretTypePlainText},
		IngressTokenHash: "hash-1",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	require.NoError(t, store.SaveAgentPushConfig(ctx, config))
	// The caller's secrets must remain plaintext after the row hook encrypted its copy.
	require.Equal(t, "client-token", config.Token.GetValue())

	got, err := store.GetAgentPushConfig(ctx, "fixture", "task-1", "cfg-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "downstream-tenant", got.Tenant)
	require.Equal(t, "https://client.example/callback", got.URL)
	require.Equal(t, "client-token", got.Token.GetValue())
	require.Equal(t, "client-credential", got.AuthCredentials.GetValue())
	require.Equal(t, "hash-1", got.IngressTokenHash)

	byHash, err := store.GetAgentPushConfigByIngressTokenHash(ctx, "fixture", "hash-1")
	require.NoError(t, err)
	require.NotNil(t, byHash)
	require.Equal(t, "cfg-1", byHash.ConfigID)
	missing, err := store.GetAgentPushConfigByIngressTokenHash(ctx, "fixture", "other")
	require.NoError(t, err)
	require.Nil(t, missing)

	// Re-registering the same key replaces the callback (upsert semantics).
	config.URL = "https://client.example/replaced"
	config.IngressTokenHash = "hash-2"
	require.NoError(t, store.SaveAgentPushConfig(ctx, config))
	listed, err := store.ListAgentPushConfigs(ctx, "fixture", "task-1")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "https://client.example/replaced", listed[0].URL)
	require.Equal(t, "hash-2", listed[0].IngressTokenHash)

	page, total, err := store.ListAgentPushConfigsPaginated(ctx, schemas.AgentPushConfigQuery{AgentNames: []string{"fixture"}, TaskID: "task-", ConfigID: "cfg-", URL: "replaced", Limit: 25})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, "fixture", page[0].AgentName)
	require.Equal(t, "task-1", page[0].TaskID)
	require.Equal(t, "cfg-1", page[0].ConfigID)
	names, err := store.ListAgentPushConfigAgentNames(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"fixture"}, names)

	deleted, err := store.DeleteAgentPushConfig(ctx, "fixture", "task-1", "cfg-1")
	require.NoError(t, err)
	require.True(t, deleted)
	deleted, err = store.DeleteAgentPushConfig(ctx, "fixture", "task-1", "cfg-1")
	require.NoError(t, err)
	require.False(t, deleted)
	gone, err := store.GetAgentPushConfig(ctx, "fixture", "task-1", "cfg-1")
	require.NoError(t, err)
	require.Nil(t, gone)
}

func TestPendingAgentPushConfigSettlementIsExact(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	for _, pending := range []struct {
		taskID string
		hash   string
	}{
		{taskID: "__bifrost_pending__:one", hash: "hash-one"},
		{taskID: "__bifrost_pending__:two", hash: "hash-two"},
	} {
		require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
			AgentName:        "fixture",
			TaskID:           pending.taskID,
			ConfigID:         "shared-config",
			URL:              "https://client.example/callback",
			IngressTokenHash: pending.hash,
			CreatedAt:        now,
			UpdatedAt:        now,
		}))
	}

	deleted, err := store.DeletePendingAgentPushConfig(ctx, "fixture", "hash-one", "__bifrost_pending__:one")
	require.NoError(t, err)
	require.True(t, deleted)
	remaining, err := store.GetAgentPushConfigByIngressTokenHash(ctx, "fixture", "hash-two")
	require.NoError(t, err)
	require.NotNil(t, remaining)

	require.NoError(t, store.BindAgentPushConfigTask(ctx, "fixture", "hash-two", "__bifrost_pending__:two", "task-two"))
	bound, err := store.GetAgentPushConfig(ctx, "fixture", "task-two", "shared-config")
	require.NoError(t, err)
	require.NotNil(t, bound)
	require.Equal(t, "hash-two", bound.IngressTokenHash)

	deleted, err = store.DeletePendingAgentPushConfig(ctx, "fixture", "hash-two", "__bifrost_pending__:two")
	require.NoError(t, err)
	require.False(t, deleted)
	bound, err = store.GetAgentPushConfig(ctx, "fixture", "task-two", "shared-config")
	require.NoError(t, err)
	require.NotNil(t, bound)
}

func TestAgentPushDeliveryOutbox(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	delivery := &schemas.AgentPushDelivery{
		ID:            "digest-1",
		AgentName:     "fixture",
		TaskID:        "task-1",
		ConfigID:      "cfg-1",
		Payload:       `{"kind":"status-update"}`,
		Status:        schemas.AgentPushDeliveryStatusPending,
		NextAttemptAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	created, err := store.CreateAgentPushDeliveryIfNotExists(ctx, delivery)
	require.NoError(t, err)
	require.True(t, created)
	// A retransmission with the same digest deduplicates.
	created, err = store.CreateAgentPushDeliveryIfNotExists(ctx, delivery)
	require.NoError(t, err)
	require.False(t, created)

	due, err := store.ListDueAgentPushDeliveries(ctx, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, due, 1)
	require.Equal(t, "digest-1", due[0].ID)

	for _, limit := range []int{0, -1} {
		due, err = store.ListDueAgentPushDeliveries(ctx, now.Add(time.Second), limit)
		require.EqualError(t, err, "delivery batch limit must be positive")
		require.Nil(t, due)
	}

	// A row scheduled in the future is not due.
	future := *delivery
	future.ID = "digest-2"
	future.NextAttemptAt = now.Add(time.Hour)
	_, err = store.CreateAgentPushDeliveryIfNotExists(ctx, &future)
	require.NoError(t, err)
	due, err = store.ListDueAgentPushDeliveries(ctx, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Len(t, due, 1)

	// Recording a dead outcome removes the row from the due set.
	leaseUntil := time.Now().UTC().Add(time.Minute)
	claimed, err := store.ClaimAgentPushDelivery(ctx, delivery.ID, "runner-1", leaseUntil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	delivery.Status = schemas.AgentPushDeliveryStatusDead
	delivery.Attempts = 3
	delivery.LastError = "downstream returned 500"
	delivery.UpdatedAt = time.Now().UTC()
	require.NoError(t, store.UpdateAgentPushDeliveryOutcome(ctx, delivery, "runner-1", leaseUntil))
	due, err = store.ListDueAgentPushDeliveries(ctx, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Empty(t, due)
}

func TestConcurrentAgentPushDeliveryClaimHasOneWinner(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	sqlDB, err := store.DB().DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	created, err := store.CreateAgentPushDeliveryIfNotExists(ctx, &schemas.AgentPushDelivery{
		ID: "claim-race", AgentName: "fixture", TaskID: "task-1", ConfigID: "cfg-1",
		Payload: `{}`, Status: schemas.AgentPushDeliveryStatusPending, NextAttemptAt: now,
		CreatedAt: now, UpdatedAt: now,
	})
	require.NoError(t, err)
	require.True(t, created)

	const contenders = 8
	start := make(chan struct{})
	results := make(chan *schemas.AgentPushDelivery, contenders)
	errors := make(chan error, contenders)
	for i := range contenders {
		go func() {
			<-start
			won, claimErr := store.ClaimAgentPushDelivery(ctx, "claim-race", fmt.Sprintf("runner-%d", i), now.Add(time.Minute))
			results <- won
			errors <- claimErr
		}()
	}
	close(start)
	wins := 0
	for range contenders {
		require.NoError(t, <-errors)
		if <-results != nil {
			wins++
		}
	}
	require.Equal(t, 1, wins)
}

func TestAgentPushDeliveryClaimAndFence(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	delivery := &schemas.AgentPushDelivery{
		ID: "claimed-delivery", AgentName: "fixture", TaskID: "task-1", ConfigID: "cfg-1",
		Payload: `{}`, Status: schemas.AgentPushDeliveryStatusPending, NextAttemptAt: now,
		CreatedAt: now, UpdatedAt: now,
	}
	created, err := store.CreateAgentPushDeliveryIfNotExists(ctx, delivery)
	require.NoError(t, err)
	require.True(t, created)

	firstLease := now.Add(time.Minute)
	claimed, err := store.ClaimAgentPushDelivery(ctx, delivery.ID, "runner-1", firstLease)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	claimed, err = store.ClaimAgentPushDelivery(ctx, delivery.ID, "runner-2", now.Add(2*time.Minute))
	require.NoError(t, err)
	require.Nil(t, claimed)

	due, err := store.ListDueAgentPushDeliveries(ctx, now.Add(time.Second), 10)
	require.NoError(t, err)
	require.Empty(t, due)

	expired := now.Add(-time.Second)
	require.NoError(t, store.DB().WithContext(ctx).Model(&tables.TableAgentPushDelivery{}).
		Where("id = ?", delivery.ID).
		Updates(map[string]any{"attempts": 1, "last_error": "first failure", "claimed_until": expired}).Error)
	secondLease := now.Add(2 * time.Minute)
	claimed, err = store.ClaimAgentPushDelivery(ctx, delivery.ID, "runner-2", secondLease)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, 1, claimed.Attempts)
	require.Equal(t, "first failure", claimed.LastError)

	staleOutcome := *delivery
	staleOutcome.Status = schemas.AgentPushDeliveryStatusDead
	staleOutcome.Attempts = 1
	staleOutcome.UpdatedAt = now.Add(time.Second)
	err = store.UpdateAgentPushDeliveryOutcome(ctx, &staleOutcome, "runner-1", firstLease)
	require.EqualError(t, err, "agent push delivery not found or no longer owned by caller")

	var row tables.TableAgentPushDelivery
	require.NoError(t, store.DB().WithContext(ctx).First(&row, "id = ?", delivery.ID).Error)
	require.Equal(t, schemas.AgentPushDeliveryStatusPending, row.Status)
	require.Equal(t, "runner-2", row.ClaimedBy)
	require.NotNil(t, row.ClaimedUntil)

	winningOutcome := *delivery
	winningOutcome.Status = schemas.AgentPushDeliveryStatusDelivered
	winningOutcome.Attempts = 1
	winningOutcome.UpdatedAt = now.Add(2 * time.Second)
	require.NoError(t, store.UpdateAgentPushDeliveryOutcome(ctx, &winningOutcome, "runner-2", secondLease))
	row = tables.TableAgentPushDelivery{}
	require.NoError(t, store.DB().WithContext(ctx).First(&row, "id = ?", delivery.ID).Error)
	require.Equal(t, schemas.AgentPushDeliveryStatusDelivered, row.Status)
	require.Equal(t, 1, row.Attempts)
	require.Empty(t, row.ClaimedBy)
	require.Nil(t, row.ClaimedUntil)
}

func TestPruneAgentPushDeliveries(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour).Truncate(time.Second)
	for _, status := range []string{schemas.AgentPushDeliveryStatusDelivered, schemas.AgentPushDeliveryStatusDead, schemas.AgentPushDeliveryStatusPending} {
		for _, age := range []struct {
			name      string
			updatedAt time.Time
			removed   bool
		}{
			{"old", cutoff.Add(-time.Second), status != schemas.AgentPushDeliveryStatusPending},
			{"boundary", cutoff, false},
			{"recent", cutoff.Add(time.Second), false},
		} {
			t.Run(status+"/"+age.name, func(t *testing.T) {
				delivery := &schemas.AgentPushDelivery{
					ID: status + "-" + age.name, AgentName: "fixture", TaskID: "task-1", ConfigID: "cfg-1",
					Status: status, Payload: `{}`, NextAttemptAt: cutoff,
					CreatedAt: cutoff.Add(-24 * time.Hour), UpdatedAt: age.updatedAt,
				}
				created, err := store.CreateAgentPushDeliveryIfNotExists(ctx, delivery)
				require.NoError(t, err)
				require.True(t, created)
				require.NoError(t, store.PruneAgentPushDeliveries(ctx, cutoff))
				// Reinsertion proves deletion, or continued deduplication for retained rows.
				created, err = store.CreateAgentPushDeliveryIfNotExists(ctx, delivery)
				require.NoError(t, err)
				require.Equal(t, age.removed, created)
			})
		}
	}
}

// pushSecretProbeEnvVar names a gateway environment variable the push secret
// tests plant; a caller secret spelled "env.<name>" must never come back as its
// contents.
const pushSecretProbeEnvVar = "BIFROST_CONFIGSTORE_PUSH_SECRET_PROBE"

// pushSecretProbeEnvValue is the gateway-owned value behind pushSecretProbeEnvVar.
const pushSecretProbeEnvValue = "gateway-owned-configstore-env-secret"

// pushSecretProbeVaultValue is what the recording vault resolver returns for
// any reference, so a resolved vault read is visible in assertions.
const pushSecretProbeVaultValue = "gateway-owned-configstore-vault-secret"

// usePushEncryptionKey sets the process encryption key for one test (empty
// disables encryption) and restores the package's test key on cleanup.
func usePushEncryptionKey(t *testing.T, key string) {
	t.Helper()
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	encrypt.Init(key, log)
	t.Cleanup(func() { encrypt.Init(testEncryptionKey, log) })
}

// recordPushVaultResolves installs a resolve-only vault hook that counts every
// call and resolves any reference to pushSecretProbeVaultValue, restoring the
// previous hooks on cleanup. Vault writes stay disabled.
func recordPushVaultResolves(t *testing.T) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	prevResolve, prevStore, prevRemove := schemas.VaultResolveHook, schemas.VaultStoreHook, schemas.VaultRemoveHook
	schemas.VaultResolveHook = func(_ context.Context, value *string) error {
		calls.Add(1)
		*value = pushSecretProbeVaultValue
		return nil
	}
	schemas.VaultStoreHook, schemas.VaultRemoveHook = nil, nil
	t.Cleanup(func() {
		schemas.VaultResolveHook, schemas.VaultStoreHook, schemas.VaultRemoveHook = prevResolve, prevStore, prevRemove
	})
	return &calls
}

// TestAgentPushConfigCallerSecretsRoundTripExactBytes pins that a new caller
// secret is stored and read back as the caller's exact bytes by every read
// (get, ingress lookup, list), however it is spelled, with no env lookup and
// no vault resolver call, on a deployment without an encryption key.
func TestAgentPushConfigCallerSecretsRoundTripExactBytes(t *testing.T) {
	t.Setenv(pushSecretProbeEnvVar, pushSecretProbeEnvValue)
	usePushEncryptionKey(t, "")
	resolves := recordPushVaultResolves(t)
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	forms := []string{
		"env." + pushSecretProbeEnvVar,
		"vault.bifrost/config_agent_push_configs/fixture/token",
		"vault.client/chosen/secret",
		`"quoted-secret"`,
		`"env.` + pushSecretProbeEnvVar + `"`,
		"ENV." + pushSecretProbeEnvVar,
		"Vault.client/chosen/secret",
		" env." + pushSecretProbeEnvVar,
		"plain-secret",
	}
	now := time.Now().UTC()
	for i, form := range forms {
		configID := fmt.Sprintf("cfg-%d", i)
		require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
			AgentName: "fixture", TaskID: "task-forms", ConfigID: configID, URL: "https://client.example/callback",
			Token:            &schemas.SecretVar{Val: form, SecretType: schemas.SecretTypePlainText},
			AuthScheme:       "Bearer",
			AuthCredentials:  &schemas.SecretVar{Val: form, SecretType: schemas.SecretTypePlainText},
			IngressTokenHash: "hash-" + configID, CreatedAt: now, UpdatedAt: now,
		}))
	}
	for i, form := range forms {
		configID := fmt.Sprintf("cfg-%d", i)
		got, err := store.GetAgentPushConfig(ctx, "fixture", "task-forms", configID)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, form, got.Token.GetValue(), "get: token for %q", form)
		require.Equal(t, form, got.AuthCredentials.GetValue(), "get: credentials for %q", form)
		require.False(t, got.Token.IsFromSecret(), "get: a caller token is never a gateway reference (%q)", form)
		byHash, err := store.GetAgentPushConfigByIngressTokenHash(ctx, "fixture", "hash-"+configID)
		require.NoError(t, err)
		require.NotNil(t, byHash)
		require.NotEqual(t, pushSecretProbeEnvValue, byHash.Token.GetValue(), "ingress lookup resolved %q against the gateway env", form)
		require.NotEqual(t, pushSecretProbeVaultValue, byHash.Token.GetValue(), "ingress lookup resolved %q against the vault", form)
	}
	listed, err := store.ListAgentPushConfigs(ctx, "fixture", "task-forms")
	require.NoError(t, err)
	require.Len(t, listed, len(forms))
	for _, row := range listed {
		require.NotEqual(t, pushSecretProbeEnvValue, row.Token.GetValue())
		require.NotEqual(t, pushSecretProbeVaultValue, row.Token.GetValue())
	}

	// NULL and empty secrets stay absent.
	require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
		AgentName: "fixture", TaskID: "task-forms", ConfigID: "cfg-null", URL: "https://client.example/callback",
		Token: &schemas.SecretVar{Val: "", SecretType: schemas.SecretTypePlainText}, IngressTokenHash: "hash-null", CreatedAt: now, UpdatedAt: now,
	}))
	null, err := store.GetAgentPushConfig(ctx, "fixture", "task-forms", "cfg-null")
	require.NoError(t, err)
	require.Equal(t, "", null.Token.GetValue())
	require.Equal(t, "", null.AuthCredentials.GetValue())
	require.Zero(t, resolves.Load(), "reading caller push secrets must never call the vault resolver")
}

// TestLegacyAgentPushConfigReferenceRowsAreSuspended pins that a row an earlier
// release wrote whose secret is spelled like a gateway reference (env., any
// vault. path including the agent's historical shared path) is never resolved
// on any read: the gateway's value never comes back and the resolver is never
// called. Literal and encrypted legacy rows keep their exact bytes.
func TestLegacyAgentPushConfigReferenceRowsAreSuspended(t *testing.T) {
	t.Setenv(pushSecretProbeEnvVar, pushSecretProbeEnvValue)
	usePushEncryptionKey(t, "legacy-row-test-encryption-key")
	resolves := recordPushVaultResolves(t)
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	ciphertext, err := encrypt.Encrypt("env." + pushSecretProbeEnvVar)
	require.NoError(t, err)
	now := time.Now().UTC()
	insert := func(configID string, token, credentials any, status string) {
		t.Helper()
		require.NoError(t, store.DB().Exec(
			"INSERT INTO config_agent_push_configs (agent_name, task_id, config_id, url, tenant, token, auth_scheme, auth_credentials, ingress_token_hash, encryption_status, created_at, updated_at) VALUES (?, ?, ?, ?, '', ?, 'Bearer', ?, ?, ?, ?, ?)",
			"fixture", "task-legacy", configID, "https://client.example/callback", token, credentials, "hash-"+configID, status, now, now,
		).Error)
	}
	insert("env", "env."+pushSecretProbeEnvVar, "env."+pushSecretProbeEnvVar, "plain_text")
	insert("vault-shared", "vault.bifrost/config_agent_push_configs/fixture/token", "vault.bifrost/config_agent_push_configs/fixture/auth_credentials", "plain_text")
	insert("vault-outside", "vault.other/secret", nil, "plain_text")
	insert("env-credentials-only", "literal-token", "env."+pushSecretProbeEnvVar, "plain_text")
	insert("literal", "legacy-literal", `legacy-"inner"-quotes`, "plain_text")
	insert("encrypted-reference-plaintext", ciphertext, ciphertext, "encrypted")

	for _, configID := range []string{"env", "vault-shared", "vault-outside", "env-credentials-only"} {
		got, err := store.GetAgentPushConfig(ctx, "fixture", "task-legacy", configID)
		require.NoError(t, err, configID)
		require.NotNil(t, got, configID)
		for _, secret := range []*schemas.SecretVar{got.Token, got.AuthCredentials} {
			require.NotEqual(t, pushSecretProbeEnvValue, secret.GetValue(), "%s: a legacy env reference was resolved", configID)
			require.NotEqual(t, pushSecretProbeVaultValue, secret.GetValue(), "%s: a legacy vault reference was resolved", configID)
		}
	}
	literal, err := store.GetAgentPushConfig(ctx, "fixture", "task-legacy", "literal")
	require.NoError(t, err)
	require.Equal(t, "legacy-literal", literal.Token.GetValue())
	require.Equal(t, `legacy-"inner"-quotes`, literal.AuthCredentials.GetValue())
	encrypted, err := store.GetAgentPushConfig(ctx, "fixture", "task-legacy", "encrypted-reference-plaintext")
	require.NoError(t, err)
	require.Equal(t, "env."+pushSecretProbeEnvVar, encrypted.Token.GetValue(), "an encrypted legacy value whose plaintext looks like a reference is the caller's bytes")
	require.Equal(t, "env."+pushSecretProbeEnvVar, encrypted.AuthCredentials.GetValue())
	require.False(t, encrypted.Token.IsFromSecret())
	require.Zero(t, resolves.Load(), "legacy push rows must never call the vault resolver")
}

// TestDeleteAgentRegistrationCascadesPushRows pins that deleting an agent
// removes only its own push configurations and deliveries.
func TestDeleteAgentRegistrationCascadesPushRows(t *testing.T) {
	usePushEncryptionKey(t, "")
	ctx := context.Background()
	store := openPushFileStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "other", AgentCardURL: "https://example.com/other", Enabled: true, CreatedAt: now, UpdatedAt: now}))
	for _, agentName := range []string{"fixture", "other"} {
		require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
			AgentName: agentName, TaskID: "task-1", ConfigID: "cfg-1", URL: "https://client.example/callback",
			Token:            &schemas.SecretVar{Val: "token-" + agentName, SecretType: schemas.SecretTypePlainText},
			IngressTokenHash: "hash-" + agentName, CreatedAt: now, UpdatedAt: now,
		}))
		created, err := store.CreateAgentPushDeliveryIfNotExists(ctx, &schemas.AgentPushDelivery{
			ID: "digest-" + agentName, AgentName: agentName, TaskID: "task-1", ConfigID: "cfg-1",
			Payload: `{"kind":"status-update"}`, Status: schemas.AgentPushDeliveryStatusPending,
			NextAttemptAt: now, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		require.True(t, created)
	}
	require.NoError(t, store.DeleteAgentRegistration(ctx, "fixture"))
	count := func(table, agentName string) int64 {
		t.Helper()
		var n int64
		require.NoError(t, store.DB().Table(table).Where("agent_name = ?", agentName).Count(&n).Error)
		return n
	}
	require.Zero(t, count("config_agent_push_configs", "fixture"))
	require.Zero(t, count("config_agent_push_deliveries", "fixture"))
	require.EqualValues(t, 1, count("config_agent_push_configs", "other"))
	require.EqualValues(t, 1, count("config_agent_push_deliveries", "other"))
	got, err := store.GetAgentPushConfig(ctx, "other", "task-1", "cfg-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "token-other", got.Token.GetValue())
}

// openPushFileStore opens a migrated SQLite config store on a file through the
// production constructor, so foreign keys and the global GORM callbacks are
// active as in a running gateway.
func openPushFileStore(t *testing.T) *RDBConfigStore {
	t.Helper()
	cs, err := NewConfigStore(context.Background(), &Config{
		Enabled: true,
		Type:    ConfigStoreTypeSQLite,
		Config:  &SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(context.Background()) })
	store, ok := cs.(*RDBConfigStore)
	require.True(t, ok)
	return store
}

// TestSaveAgentPushConfigRefusesReferenceTypedSecrets pins that the store
// accepts only the caller's literal values: a token or credentials typed as an
// env or vault reference (whose Val may already hold a resolved value) is
// refused before anything is sealed or persisted, through both the save and
// the prepare entry points.
func TestSaveAgentPushConfigRefusesReferenceTypedSecrets(t *testing.T) {
	t.Setenv(pushSecretProbeEnvVar, pushSecretProbeEnvValue)
	usePushEncryptionKey(t, "")
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	reference := func() *schemas.SecretVar { return schemas.NewSecretVar("env." + pushSecretProbeEnvVar) }
	require.True(t, reference().IsFromSecret(), "fixture: the value is reference-typed")
	for _, column := range []string{"token", "auth_credentials"} {
		config := &schemas.AgentPushConfig{AgentName: "fixture", TaskID: "task-ref", ConfigID: "cfg-" + column, URL: "https://client.example/callback", IngressTokenHash: "hash-" + column, CreatedAt: now, UpdatedAt: now}
		if column == "token" {
			config.Token = reference()
		} else {
			config.AuthScheme, config.AuthCredentials = "Bearer", reference()
		}
		require.Error(t, store.SaveAgentPushConfig(ctx, config), "%s: a reference-typed secret must be refused", column)
		_, err := store.PrepareAgentPushConfig(config)
		require.Error(t, err, "%s: prepare must refuse a reference-typed secret", column)
		got, err := store.GetAgentPushConfig(ctx, "fixture", "task-ref", "cfg-"+column)
		require.NoError(t, err)
		require.Nil(t, got, "%s: nothing may be persisted", column)
	}
}

// TestLegacyAgentPushConfigPlainRowsReadLikeEarlierReleases pins upgrade
// compatibility for unmarked plain-text rows: surrounding double quotes are
// removed exactly as the earlier reader did, interior quotes stay, and a row
// this store marked literal keeps its exact bytes.
func TestLegacyAgentPushConfigPlainRowsReadLikeEarlierReleases(t *testing.T) {
	usePushEncryptionKey(t, "")
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	insert := func(configID, value, status string, storage any) {
		t.Helper()
		require.NoError(t, store.DB().Exec(
			"INSERT INTO config_agent_push_configs (agent_name, task_id, config_id, url, tenant, token, auth_scheme, auth_credentials, ingress_token_hash, encryption_status, secret_storage, created_at, updated_at) VALUES (?, ?, ?, ?, '', ?, 'Bearer', ?, ?, ?, ?, ?, ?)",
			"fixture", "task-plain", configID, "https://client.example/callback", value, value, "hash-"+configID, status, storage, now, now,
		).Error)
	}
	insert("surrounding", `"legacy-quoted"`, "plain_text", nil)
	insert("interior", `legacy-"inner"-quotes`, "plain_text", nil)
	require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
		AgentName: "fixture", TaskID: "task-plain", ConfigID: "marked", URL: "https://client.example/callback",
		Token: &schemas.SecretVar{Val: `"new-quoted"`, SecretType: schemas.SecretTypePlainText}, IngressTokenHash: "hash-marked", CreatedAt: now, UpdatedAt: now,
	}))
	for configID, want := range map[string]string{"surrounding": "legacy-quoted", "interior": `legacy-"inner"-quotes`, "marked": `"new-quoted"`} {
		got, err := store.GetAgentPushConfig(ctx, "fixture", "task-plain", configID)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Empty(t, got.SecretsSuspended, configID)
		require.Equal(t, want, got.Token.GetValue(), configID)
	}
}

// TestAgentPushConfigRewrittenByOlderNodeIsReclassified pins that a row this
// store marked literal and an older node then rewrote (it resets the
// encryption status but leaves secret_storage) is classified from its values
// again: a reference-shaped value is suspended, never sent as a literal.
func TestAgentPushConfigRewrittenByOlderNodeIsReclassified(t *testing.T) {
	usePushEncryptionKey(t, "")
	ctx := context.Background()
	store := setupRDBTestStore(t)
	createPushFixtureAgent(t, store)
	now := time.Now().UTC()
	require.NoError(t, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
		AgentName: "fixture", TaskID: "task-rewrite", ConfigID: "cfg-1", URL: "https://client.example/callback",
		Token: &schemas.SecretVar{Val: "caller-token", SecretType: schemas.SecretTypePlainText}, IngressTokenHash: "hash-rewrite", CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, store.DB().Exec(
		"UPDATE config_agent_push_configs SET token = ?, encryption_status = ? WHERE agent_name = ? AND task_id = ? AND config_id = ?",
		"vault.bifrost/config_agent_push_configs/fixture/token", "plain_text", "fixture", "task-rewrite", "cfg-1",
	).Error)
	got, err := store.GetAgentPushConfig(ctx, "fixture", "task-rewrite", "cfg-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotEmpty(t, got.SecretsSuspended, "a reference-shaped value an older node wrote must be suspended")
	require.Nil(t, got.Token)
}

// BenchmarkAgentPushConfigDeliveryRead measures the delivery read
// (GetAgentPushConfig) of one registration carrying both callback secrets, on
// a deployment with an encryption key and on one without, through the public
// store API on a file SQLite store.
func BenchmarkAgentPushConfigDeliveryRead(b *testing.B) {
	for _, mode := range []struct{ name, key string }{{"encrypted", "push-benchmark-encryption-key"}, {"literal", ""}} {
		b.Run(mode.name, func(b *testing.B) {
			log := bifrost.NewDefaultLogger(schemas.LogLevelError)
			encrypt.Init(mode.key, log)
			b.Cleanup(func() { encrypt.Init(testEncryptionKey, log) })
			ctx := context.Background()
			cs, err := NewConfigStore(ctx, &Config{Enabled: true, Type: ConfigStoreTypeSQLite, Config: &SQLiteConfig{Path: filepath.Join(b.TempDir(), "config.db")}}, log)
			require.NoError(b, err)
			b.Cleanup(func() { _ = cs.Close(context.Background()) })
			store := cs.(*RDBConfigStore)
			now := time.Now().UTC()
			require.NoError(b, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: "fixture", AgentCardURL: "https://example.com/card", Enabled: true, CreatedAt: now, UpdatedAt: now}))
			require.NoError(b, store.SaveAgentPushConfig(ctx, &schemas.AgentPushConfig{
				AgentName: "fixture", TaskID: "task-1", ConfigID: "cfg-1", URL: "https://client.example/callback",
				Token:            &schemas.SecretVar{Val: "benchmark-callback-token-0123456789", SecretType: schemas.SecretTypePlainText},
				AuthScheme:       "Bearer",
				AuthCredentials:  &schemas.SecretVar{Val: "benchmark-callback-credentials-0123456789", SecretType: schemas.SecretTypePlainText},
				IngressTokenHash: "hash-1", CreatedAt: now, UpdatedAt: now,
			}))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				got, err := store.GetAgentPushConfig(ctx, "fixture", "task-1", "cfg-1")
				if err != nil || got == nil || got.Token.GetValue() == "" {
					b.Fatalf("delivery read failed: %v", err)
				}
			}
		})
	}
}
