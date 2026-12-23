package configstore

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	bifrost "github.com/maximhq/bifrost/core"
	mcputils "github.com/maximhq/bifrost/core/mcp/utils"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/maximhq/bifrost/framework/vectorstore"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RDBConfigStore represents a configuration store that uses a relational database.
//
// The runtime *gorm.DB is held behind an atomic.Pointer so RefreshConnectionPool
// can swap it out without tearing callers down. migrateOnFreshFn and refreshPoolFn
// are backend-specific hooks installed by the constructor (postgres vs sqlite).
type RDBConfigStore struct {
	db               atomic.Pointer[gorm.DB]
	logger           schemas.Logger
	migrateOnFreshFn func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error
	refreshPoolFn    func(ctx context.Context) error

	// relayGrantTables are the grant tables beyond virtual keys whose route lists a relay edit
	// prunes in its own transaction (see RegisterRelayGrantTable).
	relayGrantTablesMu sync.RWMutex
	relayGrantTables   []RelayGrantTable
}

// getWeight safely dereferences a *float64 weight pointer, returning 1.0 as default if nil.
// This allows distinguishing between "not set" (nil -> 1.0) and "explicitly set to 0" (0.0).
func getWeight(w *float64) float64 {
	if w == nil {
		return 1.0
	}
	return *w
}

// sortedProviderNames returns provider names in deterministic order for write paths.
func sortedProviderNames(providers map[schemas.ModelProvider]ProviderConfig) []schemas.ModelProvider {
	names := make([]schemas.ModelProvider, 0, len(providers))
	for provider := range providers {
		names = append(names, provider)
	}
	sort.Slice(names, func(i, j int) bool {
		return string(names[i]) < string(names[j])
	})
	return names
}

// sortedUintCopy returns a sorted copy of ids without mutating the caller's slice.
func sortedUintCopy(ids []uint) []uint {
	sorted := append([]uint(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

// sortTableKeysByID sorts table keys by stable database identity for deterministic writes.
func sortTableKeysByID(keys []tables.TableKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ID == keys[j].ID {
			return keys[i].KeyID < keys[j].KeyID
		}
		return keys[i].ID < keys[j].ID
	})
}

// dbForUpdate adds a PostgreSQL row-level update lock to the query.
func dbForUpdate(db *gorm.DB) *gorm.DB {
	if db.Dialector.Name() != "postgres" {
		return db
	}
	return db.Clauses(clause.Locking{Strength: "UPDATE"})
}

// clientConfigAdvisoryLockKey serializes config_client writers across replicas; 1000001 is the configstore migration lock.
const clientConfigAdvisoryLockKey = 1000002

// lockClientConfigRow serializes config_client writers for the rest of the transaction so a
// concurrent DELETE+CREATE cannot hide metadata_json from the carry-forward read. Postgres takes a
// transaction-scoped advisory lock. SQLite has no row locks: its transactions start as readers, and
// a reader that later writes after another connection committed is refused at once with "database
// is locked" (the busy timeout is not applied to that upgrade). A no-op write as the first statement
// takes the write lock up front, where the busy timeout does apply.
func lockClientConfigRow(tx *gorm.DB) error {
	switch tx.Dialector.Name() {
	case "postgres":
		return tx.Exec("SELECT pg_advisory_xact_lock(?)", clientConfigAdvisoryLockKey).Error
	case "sqlite":
		return tx.Exec("UPDATE config_client SET id = id WHERE 1 = 0").Error
	default:
		return nil
	}
}

// budgetNamesNoOwner reports whether a budget write names none of the owner columns.
func budgetNamesNoOwner(budget *tables.TableBudget) bool {
	return budget.TeamID == nil && budget.VirtualKeyID == nil && budget.ProviderConfigID == nil &&
		budget.ModelConfigID == nil && budget.CustomerID == nil && budget.BusinessUnitID == nil
}

// lockBudgetOwner locks the owning governance parent before mutating a budget row.
func lockBudgetOwner(ctx context.Context, txDB *gorm.DB, budget tables.TableBudget) error {
	switch {
	case budget.VirtualKeyID != nil && *budget.VirtualKeyID != "":
		var vk tables.TableVirtualKey
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&vk, "id = ?", *budget.VirtualKeyID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	case budget.ProviderConfigID != nil:
		var providerConfig tables.TableVirtualKeyProviderConfig
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&providerConfig, "id = ?", *budget.ProviderConfigID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	case budget.TeamID != nil && *budget.TeamID != "":
		var team tables.TableTeam
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&team, "id = ?", *budget.TeamID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	case budget.CustomerID != nil && *budget.CustomerID != "":
		var customer tables.TableCustomer
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&customer, "id = ?", *budget.CustomerID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	}
	return nil
}

func toolExecutionTimeoutDurationToStoredSeconds(timeout time.Duration) int {
	return int(math.Ceil(timeout.Seconds()))
}

func toolSyncIntervalDurationToStoredSeconds(interval time.Duration) (int, error) {
	if interval < 0 {
		return 0, fmt.Errorf("tool_sync_interval must be non-negative, got %q", interval.String())
	}
	if interval%time.Second != 0 {
		return 0, fmt.Errorf("tool_sync_interval must be a whole number of seconds, got %q", interval.String())
	}
	return int(interval / time.Second), nil
}

// schemaKeyFromTableKey converts a database key to a schema key.
func schemaKeyFromTableKey(dbKey tables.TableKey) schemas.Key {
	return schemas.Key{
		ID:                     dbKey.KeyID,
		Name:                   dbKey.Name,
		Value:                  dbKey.Value,
		Models:                 dbKey.Models,
		BlacklistedModels:      dbKey.BlacklistedModels,
		Weight:                 getWeight(dbKey.Weight),
		Enabled:                dbKey.Enabled,
		UseForBatchAPI:         dbKey.UseForBatchAPI,
		UseAnthropicEndpoints:  dbKey.UseAnthropicEndpoints,
		UseOpenAIEndpoints:     dbKey.UseOpenAIEndpoints,
		ServiceTier:            dbKey.ServiceTier,
		AzureKeyConfig:         dbKey.AzureKeyConfig,
		VertexKeyConfig:        dbKey.VertexKeyConfig,
		BedrockKeyConfig:       dbKey.BedrockKeyConfig,
		BedrockMantleKeyConfig: dbKey.BedrockMantleKeyConfig,
		SageMakerKeyConfig:     dbKey.SageMakerKeyConfig,
		Aliases:                dbKey.Aliases,
		VLLMKeyConfig:          dbKey.VLLMKeyConfig,
		ReplicateKeyConfig:     dbKey.ReplicateKeyConfig,
		OllamaKeyConfig:        dbKey.OllamaKeyConfig,
		SGLKeyConfig:           dbKey.SGLKeyConfig,
		DatabricksKeyConfig:    dbKey.DatabricksKeyConfig,
		CloudflareKeyConfig:    dbKey.CloudflareKeyConfig,
		AnthropicKeyConfig:     dbKey.AnthropicKeyConfig,
		OAuthKeyConfig:         dbKey.OAuthKeyConfig,
		ConfigHash:             dbKey.ConfigHash,
		Status:                 schemas.KeyStatusType(dbKey.Status),
		Description:            dbKey.Description,
	}
}

// tableKeyFromSchemaKey converts a schema key to a database key.
func tableKeyFromSchemaKey(provider tables.TableProvider, key schemas.Key) (tables.TableKey, error) {
	dbKey := tables.TableKey{
		Provider:               provider.Name,
		ProviderID:             provider.ID,
		KeyID:                  key.ID,
		Name:                   key.Name,
		Value:                  key.Value,
		Models:                 key.Models,
		BlacklistedModels:      key.BlacklistedModels,
		Weight:                 &key.Weight,
		Enabled:                key.Enabled,
		UseForBatchAPI:         key.UseForBatchAPI,
		UseAnthropicEndpoints:  key.UseAnthropicEndpoints,
		UseOpenAIEndpoints:     key.UseOpenAIEndpoints,
		ServiceTier:            key.ServiceTier,
		AzureKeyConfig:         key.AzureKeyConfig,
		VertexKeyConfig:        key.VertexKeyConfig,
		BedrockKeyConfig:       key.BedrockKeyConfig,
		BedrockMantleKeyConfig: key.BedrockMantleKeyConfig,
		SageMakerKeyConfig:     key.SageMakerKeyConfig,
		Aliases:                key.Aliases,
		VLLMKeyConfig:          key.VLLMKeyConfig,
		ReplicateKeyConfig:     key.ReplicateKeyConfig,
		OllamaKeyConfig:        key.OllamaKeyConfig,
		SGLKeyConfig:           key.SGLKeyConfig,
		DatabricksKeyConfig:    key.DatabricksKeyConfig,
		CloudflareKeyConfig:    key.CloudflareKeyConfig,
		AnthropicKeyConfig:     key.AnthropicKeyConfig,
		OAuthKeyConfig:         key.OAuthKeyConfig,
		ConfigHash:             key.ConfigHash,
		Status:                 string(key.Status),
		Description:            key.Description,
	}

	if key.AzureKeyConfig != nil {
		dbKey.AzureEndpoint = &key.AzureKeyConfig.Endpoint
		dbKey.AzureUseSpeechEndpoints = &key.AzureKeyConfig.UseSpeechEndpoints
		dbKey.AzureUseVoiceLiveEndpoints = &key.AzureKeyConfig.UseVoiceLiveEndpoints
	}

	if key.VertexKeyConfig != nil {
		dbKey.VertexProjectID = &key.VertexKeyConfig.ProjectID
		dbKey.VertexProjectNumber = &key.VertexKeyConfig.ProjectNumber
		dbKey.VertexRegion = &key.VertexKeyConfig.Region
		dbKey.VertexAuthCredentials = &key.VertexKeyConfig.AuthCredentials
		dbKey.VertexForceSingleRegion = &key.VertexKeyConfig.ForceSingleRegion
		dbKey.VertexUseSessionRouting = &key.VertexKeyConfig.UseSessionRouting
		dbKey.VertexUseNativeStructuredOutput = &key.VertexKeyConfig.UseNativeStructuredOutput
		wif, err := tables.MarshalVertexAWSWorkloadIdentityJSON(key.VertexKeyConfig.AWSWorkloadIdentity)
		if err != nil {
			return tables.TableKey{}, err
		}
		dbKey.VertexAWSWorkloadIdentityJSON = wif
		batchGCS, err := tables.MarshalVertexBatchGCSConfigJSON(key.VertexKeyConfig.BatchGCSConfig)
		if err != nil {
			return tables.TableKey{}, err
		}
		dbKey.VertexBatchGCSConfigJSON = batchGCS
	}

	if key.BedrockKeyConfig != nil {
		dbKey.BedrockAccessKey = &key.BedrockKeyConfig.AccessKey
		dbKey.BedrockSecretKey = &key.BedrockKeyConfig.SecretKey
		dbKey.BedrockSessionToken = key.BedrockKeyConfig.SessionToken
		dbKey.BedrockRegion = key.BedrockKeyConfig.Region
		dbKey.BedrockARN = key.BedrockKeyConfig.ARN
		dbKey.BedrockRoleARN = key.BedrockKeyConfig.RoleARN
		dbKey.BedrockExternalID = key.BedrockKeyConfig.ExternalID
		dbKey.BedrockRoleSessionName = key.BedrockKeyConfig.RoleSessionName
		dbKey.BedrockBatchRoleARN = key.BedrockKeyConfig.BatchRoleARN
		if key.BedrockKeyConfig.BatchS3Config != nil {
			data, err := sonic.Marshal(key.BedrockKeyConfig.BatchS3Config)
			if err != nil {
				return tables.TableKey{}, err
			}
			s := string(data)
			dbKey.BedrockBatchS3ConfigJSON = &s
		}
		if key.BedrockKeyConfig.Endpoints != nil {
			data, err := sonic.Marshal(key.BedrockKeyConfig.Endpoints)
			if err != nil {
				return tables.TableKey{}, err
			}
			s := string(data)
			dbKey.BedrockEndpointsJSON = &s
		}
	}

	return dbKey, nil
}

// mcpExternalURLToString converts an *schemas.SecretVar to its storage string form.
// Stores "env.MY_VAR" when sourced from an env var, or the raw URL otherwise.
func mcpExternalURLToString(e *schemas.SecretVar) string {
	if e == nil {
		return ""
	}
	if v, err := e.Value(); err == nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// UpdateClientConfig updates the client configuration in the database.
func (s *RDBConfigStore) UpdateClientConfig(ctx context.Context, config *ClientConfig) error {
	dbConfig := tables.TableClientConfig{
		DropExcessRequests:                        config.DropExcessRequests,
		InitialPoolSize:                           config.InitialPoolSize,
		EnableLogging:                             config.EnableLogging,
		DisableContentLogging:                     config.DisableContentLogging,
		RetainContentInObjectStorage:              config.RetainContentInObjectStorage,
		DisableDBPingsInHealth:                    config.DisableDBPingsInHealth,
		DumpErrorsInConsoleLogs:                   config.DumpErrorsInConsoleLogs,
		LogRetentionDays:                          config.LogRetentionDays,
		EnforceAuthOnInference:                    config.EnforceAuthOnInference,
		DualCredentialConflictBehavior:            config.DualCredentialConflictBehavior,
		SafeguardsClassifier:                      config.SafeguardsClassifier,
		SafeguardsClassifierThreshold:             config.SafeguardsClassifierThreshold,
		SafeguardsReviewerThreshold:               config.SafeguardsReviewerThreshold,
		ExtraFieldsPlacement:                      config.ExtraFieldsPlacement,
		EnforceGovernanceHeader:                   config.EnforceGovernanceHeader,
		EnforceSCIMAuth:                           config.EnforceSCIMAuth,
		PrometheusLabels:                          config.PrometheusLabels,
		AllowedOrigins:                            config.AllowedOrigins,
		AllowedHeaders:                            config.AllowedHeaders,
		MaxRequestBodySizeMB:                      config.MaxRequestBodySizeMB,
		CompatConvertTextToChat:                   config.Compat.ConvertTextToChat,
		CompatConvertChatToResponses:              config.Compat.ConvertChatToResponses,
		CompatShouldDropParams:                    config.Compat.ShouldDropParams,
		CompatShouldConvertParams:                 config.Compat.ShouldConvertParams,
		CompatAzureDeepseek:                       config.Compat.AzureDeepseek,
		CompatForceReasoningOnlyModelsToResponses: config.Compat.ForceReasoningOnlyModelsToResponses,
		CompatConvertDecisionToResponses:          config.Compat.ConvertDecisionToResponses,
		MCPAgentDepth:                             config.MCPAgentDepth,
		MCPMaxInstructionsPerClient:               config.MCPMaxInstructionsPerClient,
		MCPMaxInstructionsTotal:                   config.MCPMaxInstructionsTotal,
		MCPOpenAPIMaxSpecMB:                       config.MCPOpenAPIMaxSpecMB,
		BifrostURL:                                mcpExternalURLToString(config.BifrostURL),
		BifrostMCPAllowWrites:                     config.BifrostMCPAllowWrites,
		MCPCodeModeLimits:                         config.MCPCodeModeLimits,
		MCPOAuthPrivateAllowlist:                  config.MCPOAuthPrivateAllowlist,
		A2APrivateAllowlist:                       config.A2APrivateAllowlist,
		MCPOAuthReturnURLAllowlist:                config.MCPOAuthReturnURLAllowlist,
		MCPToolExecutionTimeout:                   config.MCPToolExecutionTimeout,
		MCPCodeModeBindingLevel:                   config.MCPCodeModeBindingLevel,
		MCPToolSyncInterval:                       config.MCPToolSyncInterval,
		MCPMaxProtocolVersion:                     config.MCPMaxProtocolVersion,
		MCPServerMaxProtocolVersion:               config.MCPServerMaxProtocolVersion,
		MCPDisableAutoToolInject:                  config.MCPDisableAutoToolInject,
		MCPEnableTempTokenAuth:                    config.MCPEnableTempTokenAuth,
		MCPLastUserCredential:                     config.MCPLastUserCredential,
		AsyncJobResultTTL:                         config.AsyncJobResultTTL,
		RequiredHeaders:                           config.RequiredHeaders,
		LoggingHeaders:                            config.LoggingHeaders,
		WhitelistedRoutes:                         config.WhitelistedRoutes,
		HideDeletedVirtualKeysInFilters:           config.HideDeletedVirtualKeysInFilters,
		DeleteExpiredVirtualKeys:                  config.DeleteExpiredVirtualKeys,
		EnforceVKObjectOwnership:                  config.EnforceVKObjectOwnership,
		SkipAccessProfileUserVirtualKeyCreation:   config.SkipAccessProfileUserVirtualKeyCreation,
		SkipAccessProfileUserVirtualKeyDeletion:   config.SkipAccessProfileUserVirtualKeyDeletion,
		EntityAccessProfileMode:                   config.EntityAccessProfileMode,
		HiddenRequestTypes:                        config.HiddenRequestTypes,
		UsageEstimationTokenizers:                 config.UsageEstimationTokenizers,
		ObjectStorageTags:                         config.ObjectStorageTags,
		RoutingChainMaxDepth:                      config.RoutingChainMaxDepth,
		MCPExternalClientURL:                      mcpExternalURLToString(config.MCPExternalClientURL),
		MCPClientMetadataURL:                      mcpExternalURLToString(config.MCPClientMetadataURL),
		MCPOAuthClientName:                        config.MCPOAuthClientName,
		MCPOAuthClientURI:                         config.MCPOAuthClientURI,
		MCPOAuthLogoURI:                           config.MCPOAuthLogoURI,
		SkillsExternalClientURL:                   mcpExternalURLToString(config.SkillsExternalClientURL),
		A2AStoreRawRequestResponse:                config.A2AStoreRawRequestResponse,
		A2AExternalClientURL:                      mcpExternalURLToString(config.A2AExternalClientURL),
		HeaderFilterConfig:                        config.HeaderFilterConfig,
		AllowPerRequestContentStorageOverride:     config.AllowPerRequestContentStorageOverride,
		AllowPerRequestRawOverride:                config.AllowPerRequestRawOverride,
		AllowDirectKeys:                           config.AllowDirectKeys,
		VKRotationCooldownNS:                      int64(config.VKRotationCooldown),
		MCPServerAuthMode:                         config.MCPServerAuthMode,
		OAuth2ServerConfig:                        config.OAuth2ServerConfig,
		WebhookConfig:                             config.WebhookConfig,
		ConfigHash:                                config.ConfigHash,
	}
	// Delete existing client config and create new one in a transaction.
	// MetadataJSON is preserved here because Metadata is a UI/admin-preferences
	// blob that is NOT part of the API-facing ClientConfig (so config.json sync
	// can never set it). Reading it inside the transaction before DELETE keeps
	// callers from clobbering UI prefs on every config write.
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockClientConfigRow(tx); err != nil {
			return err
		}
		var existing tables.TableClientConfig
		if err := dbForUpdate(tx.Select("metadata_json")).First(&existing).Error; err == nil {
			dbConfig.MetadataJSON = existing.MetadataJSON
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.TableClientConfig{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&dbConfig).Error; err != nil {
			return err
		}
		// MCPToolSyncInterval carries `gorm:"default:10"`, and Create omits a
		// zero-valued column so the database substitutes that default. 0 is a
		// legitimate value here (the built-in default), so force it through
		// explicitly. Scoped to this one column so no other defaulted field
		// changes behavior; the table holds a single row, hence the global
		// update mirroring the Delete above.
		if config.MCPToolSyncInterval == 0 {
			if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&tables.TableClientConfig{}).Update("mcp_tool_sync_interval", 0).Error; err != nil {
				return err
			}
		}
		// Same for enforce_vk_object_ownership, which defaults to true: Create would drop an
		// explicit false and the database would store true.
		if !config.EnforceVKObjectOwnership {
			if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Model(&tables.TableClientConfig{}).Update("enforce_vk_object_ownership", false).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// Ping checks if the database is reachable.
func (s *RDBConfigStore) Ping(ctx context.Context) error {
	return s.DB().WithContext(ctx).Exec("SELECT 1").Error
}

// DB returns the current runtime database connection. The returned pointer is
// only valid for the duration of the caller's operation — after a
// RefreshConnectionPool call, future DB() calls return a fresh *gorm.DB backed
// by a different *sql.DB pool. Callers that issue multiple operations should
// call DB() per operation rather than caching the pointer.
func (s *RDBConfigStore) DB() *gorm.DB {
	return s.db.Load()
}

// ScopedDB returns the DB bound to ctx with any QueryScope on ctx
// pre-applied, or the caller's transaction when one is passed, so a read
// taken inside a transaction sees that transaction's own writes instead of
// the state it started from. The scope is applied either way: reading
// through a transaction does not widen what the caller may see.
//
// Use this in read paths that should respect caller-driven row visibility.
// Use DB().WithContext(ctx) for writes and for internal lookups (e.g.
// inference VK auth) that must bypass scoping.
func (s *RDBConfigStore) ScopedDB(ctx context.Context, tx ...*gorm.DB) *gorm.DB {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	scoped := db.WithContext(ctx)
	if scope := queryscope.FromContext(ctx); scope != nil {
		scoped = scope(scoped)
	}
	return scoped
}

// RunMigration opens a throwaway connection against the same
// backing database, invokes fn with it, and closes the connection. Use this
// for DDL that must not leave cached prepared-statement plans on the runtime
// pool. After fn returns, callers should invoke RefreshConnectionPool if the
// migration altered tables the runtime pool has already queried.
//
// For SQLite, the throwaway concept doesn't apply (no server-side plan cache,
// single-writer file lock), so this runs fn against the existing *gorm.DB.
//
// Returns an error if the store was constructed without a migration hook
// wired — e.g. a direct `&RDBConfigStore{}` literal that skipped the
// newPostgresConfigStore / newSqliteConfigStore constructor. An explicit
// error is safer than a silent fallback to the runtime pool: running DDL
// on the runtime pool would reintroduce SQLSTATE 0A000.
func (s *RDBConfigStore) RunMigration(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
	if s.migrateOnFreshFn == nil {
		return fmt.Errorf("configstore: migration hook is not configured; construct the store via newPostgresConfigStore or newSqliteConfigStore")
	}
	return s.migrateOnFreshFn(ctx, fn)
}

// RefreshConnectionPool closes the runtime pool and opens a fresh one against
// the same configuration. In-flight queries on the old pool complete before
// it closes; subsequent DB() calls return the new pool, whose connections
// carry no cached plans. SQLite is a no-op.
//
// Returns an error if the store was constructed without a refresh hook wired
// (same rationale as RunMigration).
func (s *RDBConfigStore) RefreshConnectionPool(ctx context.Context) error {
	if s.refreshPoolFn == nil {
		return fmt.Errorf("configstore: refresh hook is not configured; construct the store via newPostgresConfigStore or newSqliteConfigStore")
	}
	return s.refreshPoolFn(ctx)
}

// parseGormError parses GORM errors to provide user-friendly error messages.
// Currently handles unique constraint violations and is designed to be extended
// for other error types in the future (e.g., foreign key violations, not null constraints).
func (s *RDBConfigStore) parseGormError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	errMsg := err.Error()
	// Check for unique constraint violations
	// SQLite format: "UNIQUE constraint failed: table_name.column_name"
	// PostgreSQL format: "ERROR: duplicate key value violates unique constraint"

	if strings.Contains(errMsg, "UNIQUE constraint failed") ||
		strings.Contains(errMsg, "duplicate key value violates unique constraint") {

		// Extract column name from error message
		var columnName string

		// SQLite: extract from "UNIQUE constraint failed: table.column"
		if strings.Contains(errMsg, "UNIQUE constraint failed") {
			parts := strings.Split(errMsg, "UNIQUE constraint failed:")
			if len(parts) > 1 {
				tableColumn := strings.TrimSpace(parts[1])
				// Extract column name after the last dot
				if dotIndex := strings.LastIndex(tableColumn, "."); dotIndex != -1 {
					columnName = tableColumn[dotIndex+1:]
				} else {
					columnName = tableColumn
				}
			}
		} else if strings.Contains(errMsg, "duplicate key value violates unique constraint") {
			// PostgreSQL: try to extract from constraint name or detail
			// Example: duplicate key value violates unique constraint "idx_key_name"
			// Detail: Key (name)=(value) already exists.

			// First try to extract from Detail
			if strings.Contains(errMsg, "Key (") {
				startIdx := strings.Index(errMsg, "Key (")
				if startIdx != -1 {
					rest := errMsg[startIdx+5:]
					endIdx := strings.Index(rest, ")")
					if endIdx != -1 {
						columnName = rest[:endIdx]
					}
				}
			}
			// If not found, try to parse from constraint name
			if columnName == "" {
				// Extract constraint name
				if strings.Contains(errMsg, `"`) {
					parts := strings.Split(errMsg, `"`)
					if len(parts) >= 2 {
						constraintName := parts[1]
						// Remove idx_ prefix and try to extract column name
						if strings.HasPrefix(constraintName, "idx_") {
							constraintName = constraintName[4:]
							// Find the last underscore to get column name
							if lastUnderscore := strings.LastIndex(constraintName, "_"); lastUnderscore != -1 {
								columnName = constraintName[lastUnderscore+1:]
							} else {
								columnName = constraintName
							}
						}
					}
				}
			}
		}
		// Clean up column name (remove underscores, convert to readable format)
		if columnName != "" {
			// Convert snake_case to space-separated words
			columnName = strings.ReplaceAll(columnName, "_", " ")
			// For config_keys.name uniqueness violations, give a more specific error message.
			// Scope to config_keys specifically (SQLite: "config_keys.name",
			// PostgreSQL: constraint "idx_key_name") to avoid matching other tables like
			// governance_teams.name or config_plugins.name.
			if strings.Contains(errMsg, "config_keys.name") || strings.Contains(errMsg, "idx_key_name") {
				return fmt.Errorf("API key names must be unique across providers. A key with this name %w. Rename it in the UI or config.json", ErrAlreadyExists)
			}
			return fmt.Errorf("a record with this %s %w. Please use a different value", columnName, ErrAlreadyExists)
		}
		// Fallback message if we couldn't parse the column name
		return fmt.Errorf("a record with this value %w. Please use a different value", ErrAlreadyExists)
	}

	// For other errors, return the original error
	// Future: add handling for foreign key violations, not null constraints, etc.
	return err
}

// IsRetryableTransactionError reports whether err is a Postgres deadlock (40P01) or serialization
// failure (40001). Postgres rolls the whole transaction back on either, so the caller can run it again.
func IsRetryableTransactionError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40P01" || pgErr.Code == "40001"
	}
	// Some drivers and wrappers flatten the error to text.
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE 40P01") || strings.Contains(msg, "SQLSTATE 40001") ||
		strings.Contains(msg, "deadlock detected")
}

// UpdateFrameworkConfig updates the framework configuration in the database.
func (s *RDBConfigStore) UpdateFrameworkConfig(ctx context.Context, config *tables.TableFrameworkConfig) error {
	// Update the framework configuration
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.TableFrameworkConfig{}).Error; err != nil {
			return err
		}
		return tx.Create(config).Error
	})
}

// GetFrameworkConfig retrieves the framework configuration from the database.
func (s *RDBConfigStore) GetFrameworkConfig(ctx context.Context) (*tables.TableFrameworkConfig, error) {
	var dbConfig tables.TableFrameworkConfig
	if err := s.DB().WithContext(ctx).First(&dbConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &dbConfig, nil
}

// ListFeatureFlags returns every persisted feature-flag override. Flags at
// their code default are absent from this table by design.
func (s *RDBConfigStore) ListFeatureFlags(ctx context.Context) ([]tables.TableFeatureFlag, error) {
	var rows []tables.TableFeatureFlag
	if err := s.DB().WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// UpsertFeatureFlag writes or replaces a single override row. ID is the
// primary key so concurrent writers cannot create duplicates. updatedAt is
// the caller-supplied logical timestamp used by gossip for last-write-wins.
func (s *RDBConfigStore) UpsertFeatureFlag(ctx context.Context, id string, enabled bool, updatedAt int64) error {
	row := tables.TableFeatureFlag{ID: id, Enabled: enabled, UpdatedAt: updatedAt}
	return s.DB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"enabled", "updated_at"}),
	}).Create(&row).Error
}

// GetClientConfig retrieves the client configuration from the database.
func (s *RDBConfigStore) GetClientConfig(ctx context.Context) (*ClientConfig, error) {
	var dbConfig tables.TableClientConfig
	if err := s.DB().WithContext(ctx).First(&dbConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &ClientConfig{
		DropExcessRequests:             dbConfig.DropExcessRequests,
		InitialPoolSize:                dbConfig.InitialPoolSize,
		PrometheusLabels:               dbConfig.PrometheusLabels,
		EnableLogging:                  dbConfig.EnableLogging,
		DisableContentLogging:          dbConfig.DisableContentLogging,
		RetainContentInObjectStorage:   dbConfig.RetainContentInObjectStorage,
		DisableDBPingsInHealth:         dbConfig.DisableDBPingsInHealth,
		DumpErrorsInConsoleLogs:        dbConfig.DumpErrorsInConsoleLogs,
		LogRetentionDays:               dbConfig.LogRetentionDays,
		EnforceAuthOnInference:         dbConfig.EnforceAuthOnInference,
		DualCredentialConflictBehavior: dbConfig.DualCredentialConflictBehavior,
		SafeguardsClassifier:           dbConfig.SafeguardsClassifier,
		SafeguardsClassifierThreshold:  dbConfig.SafeguardsClassifierThreshold,
		SafeguardsReviewerThreshold:    dbConfig.SafeguardsReviewerThreshold,
		ExtraFieldsPlacement:           dbConfig.ExtraFieldsPlacement,
		EnforceGovernanceHeader:        dbConfig.EnforceGovernanceHeader,
		EnforceSCIMAuth:                dbConfig.EnforceSCIMAuth,
		AllowedOrigins:                 dbConfig.AllowedOrigins,
		AllowedHeaders:                 dbConfig.AllowedHeaders,
		MaxRequestBodySizeMB:           dbConfig.MaxRequestBodySizeMB,
		Compat: CompatConfig{
			ConvertTextToChat:                   dbConfig.CompatConvertTextToChat,
			ConvertChatToResponses:              dbConfig.CompatConvertChatToResponses,
			ShouldDropParams:                    dbConfig.CompatShouldDropParams,
			ShouldConvertParams:                 dbConfig.CompatShouldConvertParams,
			AzureDeepseek:                       dbConfig.CompatAzureDeepseek,
			ForceReasoningOnlyModelsToResponses: dbConfig.CompatForceReasoningOnlyModelsToResponses,
			ConvertDecisionToResponses:          dbConfig.CompatConvertDecisionToResponses,
		},
		MCPAgentDepth:                           dbConfig.MCPAgentDepth,
		MCPMaxInstructionsPerClient:             dbConfig.MCPMaxInstructionsPerClient,
		MCPMaxInstructionsTotal:                 dbConfig.MCPMaxInstructionsTotal,
		MCPOpenAPIMaxSpecMB:                     dbConfig.MCPOpenAPIMaxSpecMB,
		BifrostURL:                              schemas.NewSecretVar(dbConfig.BifrostURL),
		BifrostMCPAllowWrites:                   dbConfig.BifrostMCPAllowWrites,
		MCPCodeModeLimits:                       dbConfig.MCPCodeModeLimits,
		MCPOAuthPrivateAllowlist:                dbConfig.MCPOAuthPrivateAllowlist,
		A2APrivateAllowlist:                     dbConfig.A2APrivateAllowlist,
		MCPOAuthReturnURLAllowlist:              dbConfig.MCPOAuthReturnURLAllowlist,
		MCPToolExecutionTimeout:                 dbConfig.MCPToolExecutionTimeout,
		MCPCodeModeBindingLevel:                 dbConfig.MCPCodeModeBindingLevel,
		MCPToolSyncInterval:                     dbConfig.MCPToolSyncInterval,
		MCPMaxProtocolVersion:                   dbConfig.MCPMaxProtocolVersion,
		MCPServerMaxProtocolVersion:             dbConfig.MCPServerMaxProtocolVersion,
		MCPDisableAutoToolInject:                dbConfig.MCPDisableAutoToolInject,
		MCPEnableTempTokenAuth:                  dbConfig.MCPEnableTempTokenAuth,
		MCPLastUserCredential:                   dbConfig.MCPLastUserCredential,
		AsyncJobResultTTL:                       dbConfig.AsyncJobResultTTL,
		RequiredHeaders:                         dbConfig.RequiredHeaders,
		LoggingHeaders:                          dbConfig.LoggingHeaders,
		WhitelistedRoutes:                       dbConfig.WhitelistedRoutes,
		HideDeletedVirtualKeysInFilters:         dbConfig.HideDeletedVirtualKeysInFilters,
		DeleteExpiredVirtualKeys:                dbConfig.DeleteExpiredVirtualKeys,
		EnforceVKObjectOwnership:                dbConfig.EnforceVKObjectOwnership,
		SkipAccessProfileUserVirtualKeyCreation: dbConfig.SkipAccessProfileUserVirtualKeyCreation,
		SkipAccessProfileUserVirtualKeyDeletion: dbConfig.SkipAccessProfileUserVirtualKeyDeletion,
		EntityAccessProfileMode:                 dbConfig.EntityAccessProfileMode,
		HiddenRequestTypes:                      dbConfig.HiddenRequestTypes,
		UsageEstimationTokenizers:               dbConfig.UsageEstimationTokenizers,
		ObjectStorageTags:                       dbConfig.ObjectStorageTags,
		RoutingChainMaxDepth:                    dbConfig.RoutingChainMaxDepth,
		MCPExternalClientURL:                    schemas.NewSecretVar(dbConfig.MCPExternalClientURL),
		MCPClientMetadataURL:                    schemas.NewSecretVar(dbConfig.MCPClientMetadataURL),
		MCPOAuthClientName:                      dbConfig.MCPOAuthClientName,
		MCPOAuthClientURI:                       dbConfig.MCPOAuthClientURI,
		MCPOAuthLogoURI:                         dbConfig.MCPOAuthLogoURI,
		SkillsExternalClientURL:                 schemas.NewSecretVar(dbConfig.SkillsExternalClientURL),
		A2AStoreRawRequestResponse:              dbConfig.A2AStoreRawRequestResponse,
		A2AExternalClientURL:                    schemas.NewSecretVar(dbConfig.A2AExternalClientURL),
		HeaderFilterConfig:                      dbConfig.HeaderFilterConfig,
		AllowPerRequestContentStorageOverride:   dbConfig.AllowPerRequestContentStorageOverride,
		AllowPerRequestRawOverride:              dbConfig.AllowPerRequestRawOverride,
		AllowDirectKeys:                         dbConfig.AllowDirectKeys,
		VKRotationCooldown:                      schemas.Duration(dbConfig.VKRotationCooldownNS),
		MCPServerAuthMode:                       dbConfig.MCPServerAuthMode,
		OAuth2ServerConfig:                      dbConfig.OAuth2ServerConfig,
		WebhookConfig:                           dbConfig.WebhookConfig,
		ConfigHash:                              dbConfig.ConfigHash,
	}, nil
}

// GetClientMetadata returns the UI/admin-preferences blob stored on config_client.
// Returns an empty (non-nil) map if no row exists yet or the blob is unset, so
// callers can read keys without nil-checking.
func (s *RDBConfigStore) GetClientMetadata(ctx context.Context) (map[string]any, error) {
	var dbConfig tables.TableClientConfig
	if err := s.DB().WithContext(ctx).First(&dbConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if dbConfig.Metadata == nil {
		return map[string]any{}, nil
	}
	return dbConfig.Metadata, nil
}

// mergeMetadataPatch applies patch into dst following JSON Merge Patch
// semantics (RFC 7386): a nil patch value deletes the key; when both the
// existing value and the patch value are objects they are merged recursively;
// any other value replaces the existing one. dst is mutated in place.
func mergeMetadataPatch(dst, patch map[string]any) {
	for k, v := range patch {
		if v == nil {
			delete(dst, k)
			continue
		}
		patchObj, patchIsObj := v.(map[string]any)
		dstObj, dstIsObj := dst[k].(map[string]any)
		if patchIsObj && dstIsObj {
			mergeMetadataPatch(dstObj, patchObj)
			continue
		}
		dst[k] = v
	}
}

// UpdateClientMetadata merges patch into the existing metadata blob and writes
// it back via a targeted UPDATE on metadata_json only — no DELETE+CREATE, no
// risk of clobbering other ClientConfig columns. The merge follows JSON Merge
// Patch semantics (RFC 7386): nested objects are merged recursively, and keys
// with a nil value in patch are removed from the blob (callers can pass
// {"key": nil} to clear, including nested keys).
func (s *RDBConfigStore) UpdateClientMetadata(ctx context.Context, patch map[string]any) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockClientConfigRow(tx); err != nil {
			return err
		}
		var existing tables.TableClientConfig
		if err := dbForUpdate(tx).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: client config must be initialized before metadata can be updated", ErrNotFound)
			}
			return err
		}
		merged := existing.Metadata
		if merged == nil {
			merged = map[string]any{}
		}
		mergeMetadataPatch(merged, patch)
		data, mErr := providerUtils.MarshalSorted(merged)
		if mErr != nil {
			return mErr
		}
		result := tx.Model(&tables.TableClientConfig{}).Where("id = ?", existing.ID).Update("metadata_json", string(data))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return fmt.Errorf("client config metadata update affected no rows")
		}
		return nil
	})
}

// UpdateProvidersConfig updates the client configuration in the database.
func (s *RDBConfigStore) UpdateProvidersConfig(ctx context.Context, providers map[schemas.ModelProvider]ProviderConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// Pre-fetch governance FK references for all existing providers in one query.
	// ProviderConfig carries no governance fields, so without this the upsert
	// below would write NULL into budget_id/rate_limit_id on every startup.
	// If the columns don't exist yet, the fetch simply returns nothing
	governanceFKs := make(map[string]tables.TableProvider)
	var existingProviders []tables.TableProvider
	providerTableName := tables.TableProvider{}.TableName()

	if s.doesColumnExist(ctx, providerTableName, "budget_id") &&
		s.doesColumnExist(ctx, providerTableName, "rate_limit_id") {
		if err := txDB.WithContext(ctx).
			Select("name", "budget_id", "rate_limit_id").
			Find(&existingProviders).Error; err != nil {
			return fmt.Errorf("failed to prefetch provider governance fks: %w", err)
		}
		for _, p := range existingProviders {
			governanceFKs[p.Name] = p
		}
	}

	for _, providerName := range sortedProviderNames(providers) {
		providerConfig := providers[providerName]
		dbProvider := tables.TableProvider{
			Name:                     string(providerName),
			NetworkConfig:            providerConfig.NetworkConfig,
			ConcurrencyAndBufferSize: providerConfig.ConcurrencyAndBufferSize,
			ProxyConfig:              providerConfig.ProxyConfig,
			SendBackRawRequest:       providerConfig.SendBackRawRequest,
			SendBackRawResponse:      providerConfig.SendBackRawResponse,
			StoreRawRequestResponse:  providerConfig.StoreRawRequestResponse,
			IgnoreProviderCost:       providerConfig.IgnoreProviderCost,
			RawRequestResponseMode:   string(providerConfig.RawRequestResponseMode),
			CustomProviderConfig:     providerConfig.CustomProviderConfig,
			OpenAIConfig:             providerConfig.OpenAIConfig,
			SafeguardsClassifier:     providerConfig.SafeguardsClassifier,
			PromptCache:              providerConfig.PromptCache,
			InjectedTools:            providerConfig.InjectedTools,
			Passthrough:              providerConfig.Passthrough,
			OnClientDisconnect:       providerConfig.OnClientDisconnect,
			ConfigHash:               providerConfig.ConfigHash,
			Status:                   providerConfig.Status,
			Description:              providerConfig.Description,
		}

		// Carry over governance FKs from the existing row so UpdateAll never
		// overwrites them with NULL. New providers (not in governanceFKs) correctly
		// start with nil governance — governance is never set via the file sync path.
		if existing, ok := governanceFKs[string(providerName)]; ok {
			dbProvider.BudgetID = existing.BudgetID
			dbProvider.RateLimitID = existing.RateLimitID
		}

		// Upsert provider (create or update if exists).
		if err := txDB.WithContext(ctx).Clauses(
			clause.OnConflict{
				Columns:   []clause.Column{{Name: "name"}},
				UpdateAll: true,
			},
			clause.Returning{Columns: []clause.Column{{Name: "id"}}},
		).Create(&dbProvider).Error; err != nil {
			return s.parseGormError(err)
		}

		// Create keys for this provider
		dbKeys := make([]tables.TableKey, 0, len(providerConfig.Keys))
		for _, key := range providerConfig.Keys {
			// Use existing ConfigHash if set (came from reconciliation with DB),
			// otherwise generate new hash (new key from config.json)
			keyHash := key.ConfigHash
			if keyHash == "" {
				var err error
				keyHash, err = GenerateKeyHash(key)
				if err != nil {
					return fmt.Errorf("failed to generate key hash: %w", err)
				}
			}
			dbKey := tables.TableKey{
				Provider:               dbProvider.Name,
				ProviderID:             dbProvider.ID,
				KeyID:                  key.ID,
				Name:                   key.Name,
				Value:                  key.Value,
				Models:                 key.Models,
				BlacklistedModels:      key.BlacklistedModels,
				Weight:                 &key.Weight,
				Enabled:                key.Enabled,
				UseForBatchAPI:         key.UseForBatchAPI,
				UseAnthropicEndpoints:  key.UseAnthropicEndpoints,
				UseOpenAIEndpoints:     key.UseOpenAIEndpoints,
				ServiceTier:            key.ServiceTier,
				AzureKeyConfig:         key.AzureKeyConfig,
				VertexKeyConfig:        key.VertexKeyConfig,
				BedrockKeyConfig:       key.BedrockKeyConfig,
				BedrockMantleKeyConfig: key.BedrockMantleKeyConfig,
				SageMakerKeyConfig:     key.SageMakerKeyConfig,
				Aliases:                key.Aliases,
				VLLMKeyConfig:          key.VLLMKeyConfig,
				ReplicateKeyConfig:     key.ReplicateKeyConfig,
				OllamaKeyConfig:        key.OllamaKeyConfig,
				SGLKeyConfig:           key.SGLKeyConfig,
				DatabricksKeyConfig:    key.DatabricksKeyConfig,
				CloudflareKeyConfig:    key.CloudflareKeyConfig,
				AnthropicKeyConfig:     key.AnthropicKeyConfig,
				OAuthKeyConfig:         key.OAuthKeyConfig,
				ConfigHash:             keyHash,
				Status:                 string(key.Status),
				Description:            key.Description,
			}

			// Handle Azure config
			if key.AzureKeyConfig != nil {
				dbKey.AzureEndpoint = &key.AzureKeyConfig.Endpoint
				dbKey.AzureUseSpeechEndpoints = &key.AzureKeyConfig.UseSpeechEndpoints
				dbKey.AzureUseVoiceLiveEndpoints = &key.AzureKeyConfig.UseVoiceLiveEndpoints
			}

			// Handle Vertex config
			if key.VertexKeyConfig != nil {
				dbKey.VertexProjectID = &key.VertexKeyConfig.ProjectID
				dbKey.VertexProjectNumber = &key.VertexKeyConfig.ProjectNumber
				dbKey.VertexRegion = &key.VertexKeyConfig.Region
				dbKey.VertexAuthCredentials = &key.VertexKeyConfig.AuthCredentials
				dbKey.VertexForceSingleRegion = &key.VertexKeyConfig.ForceSingleRegion
				dbKey.VertexUseSessionRouting = &key.VertexKeyConfig.UseSessionRouting
				dbKey.VertexUseNativeStructuredOutput = &key.VertexKeyConfig.UseNativeStructuredOutput
				wif, err := tables.MarshalVertexAWSWorkloadIdentityJSON(key.VertexKeyConfig.AWSWorkloadIdentity)
				if err != nil {
					return err
				}
				dbKey.VertexAWSWorkloadIdentityJSON = wif
				batchGCS, err := tables.MarshalVertexBatchGCSConfigJSON(key.VertexKeyConfig.BatchGCSConfig)
				if err != nil {
					return err
				}
				dbKey.VertexBatchGCSConfigJSON = batchGCS
			}

			// Handle Bedrock config
			if key.BedrockKeyConfig != nil {
				dbKey.BedrockAccessKey = &key.BedrockKeyConfig.AccessKey
				dbKey.BedrockSecretKey = &key.BedrockKeyConfig.SecretKey
				dbKey.BedrockSessionToken = key.BedrockKeyConfig.SessionToken
				dbKey.BedrockRegion = key.BedrockKeyConfig.Region
				dbKey.BedrockARN = key.BedrockKeyConfig.ARN
				dbKey.BedrockRoleARN = key.BedrockKeyConfig.RoleARN
				dbKey.BedrockExternalID = key.BedrockKeyConfig.ExternalID
				dbKey.BedrockRoleSessionName = key.BedrockKeyConfig.RoleSessionName
				dbKey.BedrockBatchRoleARN = key.BedrockKeyConfig.BatchRoleARN
				if key.BedrockKeyConfig.BatchS3Config != nil {
					data, err := sonic.Marshal(key.BedrockKeyConfig.BatchS3Config)
					if err != nil {
						return err
					}
					s := string(data)
					dbKey.BedrockBatchS3ConfigJSON = &s
				}
				if key.BedrockKeyConfig.Endpoints != nil {
					data, err := sonic.Marshal(key.BedrockKeyConfig.Endpoints)
					if err != nil {
						return err
					}
					s := string(data)
					dbKey.BedrockEndpointsJSON = &s
				}
			} else {
				dbKey.BedrockBatchS3ConfigJSON = nil
				dbKey.BedrockEndpointsJSON = nil
			}

			dbKeys = append(dbKeys, dbKey)
		}

		// Upsert keys to handle duplicates properly
		for _, dbKey := range dbKeys {
			// First try to find existing key by KeyID
			var existingKey tables.TableKey
			result := txDB.WithContext(ctx).Where("key_id = ?", dbKey.KeyID).First(&existingKey)

			if result.Error == nil {
				// Update existing key with new data
				dbKey.ID = existingKey.ID                 // Keep the same database ID
				dbKey.ProviderID = existingKey.ProviderID // Preserve the existing ProviderID
				if dbKey.Enabled == nil {
					dbKey.Enabled = existingKey.Enabled // Keep the stored value unless the file sets enabled
				}
				dbKey.Status = existingKey.Status                     // Preserve status (UI-managed)
				dbKey.Description = existingKey.Description           // Preserve description (UI-managed)
				dbKey.EncryptionStatus = existingKey.EncryptionStatus // Preserve encryption status
				dbKey.CreatedAt = existingKey.CreatedAt               // Preserve original creation timestamp
				if err := txDB.WithContext(ctx).Save(&dbKey).Error; err != nil {
					return s.parseGormError(err)
				}
			} else if errors.Is(result.Error, gorm.ErrRecordNotFound) {
				// KeyID not found, try fallback lookup by Name (handles config reload with new UUID)
				result = txDB.WithContext(ctx).Where("name = ?", dbKey.Name).First(&existingKey)
				if result.Error == nil {
					// Found by name - update existing key, preserve original KeyID
					dbKey.ID = existingKey.ID                 // Keep the same database ID
					dbKey.KeyID = existingKey.KeyID           // Preserve original KeyID
					dbKey.ProviderID = existingKey.ProviderID // Preserve the existing ProviderID
					if dbKey.Enabled == nil {
						dbKey.Enabled = existingKey.Enabled // Keep the stored value unless the file sets enabled
					}
					dbKey.Status = existingKey.Status                     // Preserve status (UI-managed)
					dbKey.Description = existingKey.Description           // Preserve description (UI-managed)
					dbKey.EncryptionStatus = existingKey.EncryptionStatus // Preserve encryption status
					dbKey.CreatedAt = existingKey.CreatedAt               // Preserve original creation timestamp
					if err := txDB.WithContext(ctx).Save(&dbKey).Error; err != nil {
						return s.parseGormError(err)
					}
				} else if errors.Is(result.Error, gorm.ErrRecordNotFound) {
					// Neither KeyID nor Name found - create new key
					if err := txDB.WithContext(ctx).Create(&dbKey).Error; err != nil {
						return s.parseGormError(err)
					}
				} else {
					// Other error occurred during name lookup
					return result.Error
				}
			} else {
				// Other error occurred
				return result.Error
			}
		}
	}
	return nil
}

// deleteJoinRowsForRemovedProviderKeys removes join-table entries that reference keys
// that are being deleted by UpdateProvider, for every VK provider config of
// provider. The caller MUST have already locked those VKPC rows (FOR UPDATE)
// before calling, so this helper performs no locking of its own. This keeps the
// resource order config_providers -> VKPC -> config_keys consistent with
// DeleteProvider and UpdateVirtualKeyProviderConfig.
//
// One statement covers every config: the provider's configs are selected by a
// subquery (idx_vk_provider_configs_provider) and the removed keys by
// idx_vkpc_keys_table_key_id, instead of one DELETE per config.
func (s *RDBConfigStore) deleteJoinRowsForRemovedProviderKeys(ctx context.Context, txDB *gorm.DB, provider string, lockedVKPCCount int, removedKeyIDs []uint) error {
	if len(removedKeyIDs) == 0 || lockedVKPCCount == 0 {
		return nil
	}
	providerConfigIDs := txDB.WithContext(ctx).Model(&tables.TableVirtualKeyProviderConfig{}).Select("id").Where("provider = ?", provider)
	return txDB.WithContext(ctx).
		Where("table_key_id IN ? AND table_virtual_key_provider_config_id IN (?)", removedKeyIDs, providerConfigIDs).
		Delete(&tables.TableVirtualKeyProviderConfigKey{}).Error
}

// cleanupVirtualKeyProviderConfigsForDeletedProvider removes every VK provider
// config of provider together with what each one owns, with the same effect as
// calling DeleteVirtualKeyProviderConfig on each: the config-key join rows, the
// budgets owned by the config, the config row, then the config's rate limit.
// The rows are first locked FOR UPDATE in id order (same lock order as before),
// then each child table is cleared with one set-based statement, so the cost no
// longer grows by several round trips per VK.
func (s *RDBConfigStore) cleanupVirtualKeyProviderConfigsForDeletedProvider(ctx context.Context, txDB *gorm.DB, provider string) error {
	type lockedConfig struct {
		ID          uint
		RateLimitID *string
	}
	var locked []lockedConfig
	if err := dbForUpdate(txDB.WithContext(ctx)).
		Model(&tables.TableVirtualKeyProviderConfig{}).
		Select("id", "rate_limit_id").
		Where("provider = ?", provider).
		Order("id ASC").
		Find(&locked).Error; err != nil {
		return err
	}
	if len(locked) == 0 {
		return nil
	}
	rateLimitIDs := make([]string, 0, len(locked))
	for _, c := range locked {
		if c.RateLimitID != nil {
			rateLimitIDs = append(rateLimitIDs, *c.RateLimitID)
		}
	}

	db := txDB.WithContext(ctx)
	providerConfigIDs := db.Model(&tables.TableVirtualKeyProviderConfig{}).Select("id").Where("provider = ?", provider)
	// Children before parents: join rows and budgets reference the config row.
	if err := db.Where("table_virtual_key_provider_config_id IN (?)", providerConfigIDs).
		Delete(&tables.TableVirtualKeyProviderConfigKey{}).Error; err != nil {
		return err
	}
	if err := db.Where("provider_config_id IN (?)", providerConfigIDs).Delete(&tables.TableBudget{}).Error; err != nil {
		return err
	}
	if err := db.Where("provider = ?", provider).Delete(&tables.TableVirtualKeyProviderConfig{}).Error; err != nil {
		return err
	}
	// Rate limits last: the config rows held the FK to them. The ids travel as one
	// bound parameter, so 100k configs never hit the bind-parameter limit.
	if len(rateLimitIDs) > 0 {
		inClause, arg := queryscope.InStrings(db, "id", rateLimitIDs)
		if err := db.Where(inClause, arg).Delete(&tables.TableRateLimit{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// UpdateProvider updates a single provider configuration in the database without deleting/recreating.
func (s *RDBConfigStore) UpdateProvider(ctx context.Context, provider schemas.ModelProvider, config ProviderConfig, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateProvider(ctx, provider, config, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]
	// Find the existing provider
	var dbProvider tables.TableProvider
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("name = ?", string(provider)).First(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	// Create a deep copy of the config to avoid modifying the original
	configCopy, err := deepCopy(config)
	if err != nil {
		return err
	}
	// Preserve ConfigHash (it has json:"-" tag so deepCopy via JSON doesn't copy it)
	configCopy.ConfigHash = config.ConfigHash
	// Update provider fields
	dbProvider.NetworkConfig = configCopy.NetworkConfig
	dbProvider.ConcurrencyAndBufferSize = configCopy.ConcurrencyAndBufferSize
	dbProvider.ProxyConfig = configCopy.ProxyConfig
	dbProvider.SendBackRawRequest = configCopy.SendBackRawRequest
	dbProvider.SendBackRawResponse = configCopy.SendBackRawResponse
	dbProvider.StoreRawRequestResponse = configCopy.StoreRawRequestResponse
	dbProvider.IgnoreProviderCost = configCopy.IgnoreProviderCost
	dbProvider.RawRequestResponseMode = string(configCopy.RawRequestResponseMode)
	dbProvider.CustomProviderConfig = configCopy.CustomProviderConfig
	dbProvider.OpenAIConfig = configCopy.OpenAIConfig
	dbProvider.SafeguardsClassifier = configCopy.SafeguardsClassifier
	dbProvider.PromptCache = configCopy.PromptCache
	dbProvider.InjectedTools = configCopy.InjectedTools
	dbProvider.Passthrough = configCopy.Passthrough
	dbProvider.OnClientDisconnect = configCopy.OnClientDisconnect
	dbProvider.ConfigHash = configCopy.ConfigHash

	// Save the updated provider
	if err := txDB.WithContext(ctx).Save(&dbProvider).Error; err != nil {
		return s.parseGormError(err)
	}

	// Lock VKPC rows for this provider BEFORE locking config_keys so that the
	// resource order matches DeleteProvider and concurrent UpdateVirtualKeyProviderConfig
	// (which holds a VKPC row and then needs FK locks on config_keys via the join table).
	// Without this pre-lock the two paths invert on config_keys vs. VKPC and deadlock (40P01).
	// Only the ids are read: the lock is the point, and loading full rows cost
	// one row per VK holding this provider.
	var providerVKPCIDs []uint
	if err := dbForUpdate(txDB.WithContext(ctx)).
		Model(&tables.TableVirtualKeyProviderConfig{}).
		Where("provider = ?", dbProvider.Name).
		Order("id ASC").
		Pluck("id", &providerVKPCIDs).Error; err != nil {
		return err
	}

	// Get existing keys for this provider
	var existingKeys []tables.TableKey
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("provider_id = ?", dbProvider.ID).Order("id ASC").Find(&existingKeys).Error; err != nil {
		return err
	}

	// Create a map of existing keys by KeyID for quick lookup
	existingKeysMap := make(map[string]tables.TableKey)
	for _, key := range existingKeys {
		existingKeysMap[key.KeyID] = key
	}

	// Process each key in the new config
	for _, key := range configCopy.Keys {
		// Generate key hash
		keyHash, err := GenerateKeyHash(key)
		if err != nil {
			return fmt.Errorf("failed to generate key hash: %w", err)
		}
		dbKey := tables.TableKey{
			Provider:               dbProvider.Name,
			ProviderID:             dbProvider.ID,
			KeyID:                  key.ID,
			Name:                   key.Name,
			Value:                  key.Value,
			Models:                 key.Models,
			BlacklistedModels:      key.BlacklistedModels,
			Weight:                 &key.Weight,
			Enabled:                key.Enabled,
			UseForBatchAPI:         key.UseForBatchAPI,
			UseAnthropicEndpoints:  key.UseAnthropicEndpoints,
			UseOpenAIEndpoints:     key.UseOpenAIEndpoints,
			ServiceTier:            key.ServiceTier,
			AzureKeyConfig:         key.AzureKeyConfig,
			VertexKeyConfig:        key.VertexKeyConfig,
			BedrockKeyConfig:       key.BedrockKeyConfig,
			BedrockMantleKeyConfig: key.BedrockMantleKeyConfig,
			SageMakerKeyConfig:     key.SageMakerKeyConfig,
			Aliases:                key.Aliases,
			VLLMKeyConfig:          key.VLLMKeyConfig,
			ReplicateKeyConfig:     key.ReplicateKeyConfig,
			OllamaKeyConfig:        key.OllamaKeyConfig,
			SGLKeyConfig:           key.SGLKeyConfig,
			DatabricksKeyConfig:    key.DatabricksKeyConfig,
			CloudflareKeyConfig:    key.CloudflareKeyConfig,
			AnthropicKeyConfig:     key.AnthropicKeyConfig,
			OAuthKeyConfig:         key.OAuthKeyConfig,
			ConfigHash:             keyHash,
			Status:                 string(key.Status),
			Description:            key.Description,
		}

		// Handle Azure config
		if key.AzureKeyConfig != nil {
			dbKey.AzureEndpoint = &key.AzureKeyConfig.Endpoint
			dbKey.AzureUseSpeechEndpoints = &key.AzureKeyConfig.UseSpeechEndpoints
			dbKey.AzureUseVoiceLiveEndpoints = &key.AzureKeyConfig.UseVoiceLiveEndpoints
		}

		// Handle Vertex config
		if key.VertexKeyConfig != nil {
			dbKey.VertexProjectID = &key.VertexKeyConfig.ProjectID
			dbKey.VertexProjectNumber = &key.VertexKeyConfig.ProjectNumber
			dbKey.VertexRegion = &key.VertexKeyConfig.Region
			dbKey.VertexAuthCredentials = &key.VertexKeyConfig.AuthCredentials
			dbKey.VertexForceSingleRegion = &key.VertexKeyConfig.ForceSingleRegion
			dbKey.VertexUseSessionRouting = &key.VertexKeyConfig.UseSessionRouting
			wif, err := tables.MarshalVertexAWSWorkloadIdentityJSON(key.VertexKeyConfig.AWSWorkloadIdentity)
			if err != nil {
				return err
			}
			dbKey.VertexAWSWorkloadIdentityJSON = wif
			batchGCS, err := tables.MarshalVertexBatchGCSConfigJSON(key.VertexKeyConfig.BatchGCSConfig)
			if err != nil {
				return err
			}
			dbKey.VertexBatchGCSConfigJSON = batchGCS
		}

		// Handle Bedrock config
		if key.BedrockKeyConfig != nil {
			dbKey.BedrockAccessKey = &key.BedrockKeyConfig.AccessKey
			dbKey.BedrockSecretKey = &key.BedrockKeyConfig.SecretKey
			dbKey.BedrockSessionToken = key.BedrockKeyConfig.SessionToken
			dbKey.BedrockRegion = key.BedrockKeyConfig.Region
			dbKey.BedrockARN = key.BedrockKeyConfig.ARN
			dbKey.BedrockRoleARN = key.BedrockKeyConfig.RoleARN
			dbKey.BedrockExternalID = key.BedrockKeyConfig.ExternalID
			dbKey.BedrockRoleSessionName = key.BedrockKeyConfig.RoleSessionName
			dbKey.BedrockBatchRoleARN = key.BedrockKeyConfig.BatchRoleARN
			if key.BedrockKeyConfig.BatchS3Config != nil {
				data, err := sonic.Marshal(key.BedrockKeyConfig.BatchS3Config)
				if err != nil {
					return err
				}
				s := string(data)
				dbKey.BedrockBatchS3ConfigJSON = &s
			} else {
				dbKey.BedrockBatchS3ConfigJSON = nil
			}
			if key.BedrockKeyConfig.Endpoints != nil {
				data, err := sonic.Marshal(key.BedrockKeyConfig.Endpoints)
				if err != nil {
					return err
				}
				s := string(data)
				dbKey.BedrockEndpointsJSON = &s
			} else {
				dbKey.BedrockEndpointsJSON = nil
			}
		}

		// Check if this key already exists
		if existingKey, exists := existingKeysMap[key.ID]; exists {
			dbKey.ID = existingKey.ID                             // Keep the same database ID
			dbKey.ConfigHash = existingKey.ConfigHash             // Preserve config hash
			dbKey.Status = existingKey.Status                     // Preserve status (UI-managed)
			dbKey.Description = existingKey.Description           // Preserve description (UI-managed)
			dbKey.EncryptionStatus = existingKey.EncryptionStatus // Preserve encryption status
			dbKey.CreatedAt = existingKey.CreatedAt               // Preserve original creation timestamp
			if err := txDB.WithContext(ctx).Save(&dbKey).Error; err != nil {
				return s.parseGormError(err)
			}
			delete(existingKeysMap, key.ID)
		} else {
			if err := txDB.WithContext(ctx).Create(&dbKey).Error; err != nil {
				return s.parseGormError(err)
			}
		}
	}

	removedProviderKeyIDs := make([]uint, 0, len(existingKeysMap))
	for _, keyToDelete := range existingKeysMap {
		removedProviderKeyIDs = append(removedProviderKeyIDs, keyToDelete.ID)
	}
	removedProviderKeyIDs = sortedUintCopy(removedProviderKeyIDs)
	if err := s.deleteJoinRowsForRemovedProviderKeys(ctx, txDB, dbProvider.Name, len(providerVKPCIDs), removedProviderKeyIDs); err != nil {
		return err
	}

	// Delete keys that are no longer in the new config
	removedKeys := make([]tables.TableKey, 0, len(existingKeysMap))
	for _, keyToDelete := range existingKeysMap {
		removedKeys = append(removedKeys, keyToDelete)
	}
	sortTableKeysByID(removedKeys)
	for _, keyToDelete := range removedKeys {
		if err := txDB.WithContext(ctx).Delete(&keyToDelete).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	}

	return nil
}

// AddProvider creates a new provider configuration in the database.
func (s *RDBConfigStore) AddProvider(ctx context.Context, provider schemas.ModelProvider, config ProviderConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// Create a deep copy of the config to avoid modifying the original
	configCopy, err := deepCopy(config)
	if err != nil {
		return err
	}
	// Preserve ConfigHash (it has json:"-" tag so deepCopy via JSON doesn't copy it)
	configCopy.ConfigHash = config.ConfigHash
	// Create new provider
	dbProvider := tables.TableProvider{
		Name:                     string(provider),
		NetworkConfig:            configCopy.NetworkConfig,
		ConcurrencyAndBufferSize: configCopy.ConcurrencyAndBufferSize,
		ProxyConfig:              configCopy.ProxyConfig,
		SendBackRawRequest:       configCopy.SendBackRawRequest,
		SendBackRawResponse:      configCopy.SendBackRawResponse,
		StoreRawRequestResponse:  configCopy.StoreRawRequestResponse,
		IgnoreProviderCost:       configCopy.IgnoreProviderCost,
		RawRequestResponseMode:   string(configCopy.RawRequestResponseMode),
		CustomProviderConfig:     configCopy.CustomProviderConfig,
		OpenAIConfig:             configCopy.OpenAIConfig,
		SafeguardsClassifier:     configCopy.SafeguardsClassifier,
		PromptCache:              configCopy.PromptCache,
		InjectedTools:            configCopy.InjectedTools,
		Passthrough:              configCopy.Passthrough,
		OnClientDisconnect:       configCopy.OnClientDisconnect,
		ConfigHash:               configCopy.ConfigHash,
	}
	// Create the provider
	if err := txDB.WithContext(ctx).Create(&dbProvider).Error; err != nil {
		return s.parseGormError(err)
	}
	// Create keys for this provider
	for _, key := range configCopy.Keys {
		dbKey := tables.TableKey{
			Provider:               dbProvider.Name,
			ProviderID:             dbProvider.ID,
			KeyID:                  key.ID,
			Name:                   key.Name,
			Value:                  key.Value,
			Models:                 key.Models,
			BlacklistedModels:      key.BlacklistedModels,
			Weight:                 &key.Weight,
			Enabled:                key.Enabled,
			UseForBatchAPI:         key.UseForBatchAPI,
			UseAnthropicEndpoints:  key.UseAnthropicEndpoints,
			UseOpenAIEndpoints:     key.UseOpenAIEndpoints,
			ServiceTier:            key.ServiceTier,
			AzureKeyConfig:         key.AzureKeyConfig,
			VertexKeyConfig:        key.VertexKeyConfig,
			BedrockKeyConfig:       key.BedrockKeyConfig,
			BedrockMantleKeyConfig: key.BedrockMantleKeyConfig,
			SageMakerKeyConfig:     key.SageMakerKeyConfig,
			Aliases:                key.Aliases,
			VLLMKeyConfig:          key.VLLMKeyConfig,
			ReplicateKeyConfig:     key.ReplicateKeyConfig,
			OllamaKeyConfig:        key.OllamaKeyConfig,
			SGLKeyConfig:           key.SGLKeyConfig,
			DatabricksKeyConfig:    key.DatabricksKeyConfig,
			CloudflareKeyConfig:    key.CloudflareKeyConfig,
			AnthropicKeyConfig:     key.AnthropicKeyConfig,
			OAuthKeyConfig:         key.OAuthKeyConfig,
			ConfigHash:             key.ConfigHash,
			Status:                 string(key.Status),
			Description:            key.Description,
		}
		// Handle Azure config
		if key.AzureKeyConfig != nil {
			dbKey.AzureEndpoint = &key.AzureKeyConfig.Endpoint
			dbKey.AzureUseSpeechEndpoints = &key.AzureKeyConfig.UseSpeechEndpoints
			dbKey.AzureUseVoiceLiveEndpoints = &key.AzureKeyConfig.UseVoiceLiveEndpoints
		}
		// Handle Vertex config
		if key.VertexKeyConfig != nil {
			dbKey.VertexProjectID = &key.VertexKeyConfig.ProjectID
			dbKey.VertexProjectNumber = &key.VertexKeyConfig.ProjectNumber
			dbKey.VertexRegion = &key.VertexKeyConfig.Region
			dbKey.VertexAuthCredentials = &key.VertexKeyConfig.AuthCredentials
			dbKey.VertexForceSingleRegion = &key.VertexKeyConfig.ForceSingleRegion
			dbKey.VertexUseSessionRouting = &key.VertexKeyConfig.UseSessionRouting
			wif, err := tables.MarshalVertexAWSWorkloadIdentityJSON(key.VertexKeyConfig.AWSWorkloadIdentity)
			if err != nil {
				return err
			}
			dbKey.VertexAWSWorkloadIdentityJSON = wif
			batchGCS, err := tables.MarshalVertexBatchGCSConfigJSON(key.VertexKeyConfig.BatchGCSConfig)
			if err != nil {
				return err
			}
			dbKey.VertexBatchGCSConfigJSON = batchGCS
		}
		// Handle Bedrock config
		if key.BedrockKeyConfig != nil {
			dbKey.BedrockAccessKey = &key.BedrockKeyConfig.AccessKey
			dbKey.BedrockSecretKey = &key.BedrockKeyConfig.SecretKey
			dbKey.BedrockSessionToken = key.BedrockKeyConfig.SessionToken
			dbKey.BedrockRegion = key.BedrockKeyConfig.Region
			dbKey.BedrockARN = key.BedrockKeyConfig.ARN
			dbKey.BedrockRoleARN = key.BedrockKeyConfig.RoleARN
			dbKey.BedrockExternalID = key.BedrockKeyConfig.ExternalID
			dbKey.BedrockRoleSessionName = key.BedrockKeyConfig.RoleSessionName
			dbKey.BedrockBatchRoleARN = key.BedrockKeyConfig.BatchRoleARN
			if key.BedrockKeyConfig.BatchS3Config != nil {
				data, err := sonic.Marshal(key.BedrockKeyConfig.BatchS3Config)
				if err != nil {
					return err
				}
				s := string(data)
				dbKey.BedrockBatchS3ConfigJSON = &s
			} else {
				dbKey.BedrockBatchS3ConfigJSON = nil
			}
			if key.BedrockKeyConfig.Endpoints != nil {
				data, err := sonic.Marshal(key.BedrockKeyConfig.Endpoints)
				if err != nil {
					return err
				}
				s := string(data)
				dbKey.BedrockEndpointsJSON = &s
			} else {
				dbKey.BedrockEndpointsJSON = nil
			}
		}

		// Create the key
		if err := txDB.WithContext(ctx).Create(&dbKey).Error; err != nil {
			return s.parseGormError(err)
		}
	}

	return nil
}

// DeleteProvider deletes a single provider and all its associated keys from the database.
func (s *RDBConfigStore) DeleteProvider(ctx context.Context, provider schemas.ModelProvider, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteProvider(ctx, provider, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]
	// Find the existing provider
	var dbProvider tables.TableProvider
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("name = ?", string(provider)).First(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	if err := s.cleanupVirtualKeyProviderConfigsForDeletedProvider(ctx, txDB, dbProvider.Name); err != nil {
		return err
	}

	// Store the budget and rate limit IDs before deleting
	budgetID := dbProvider.BudgetID
	rateLimitID := dbProvider.RateLimitID

	// Delete the provider first (keys will be deleted due to CASCADE constraint)
	if err := txDB.WithContext(ctx).Delete(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	// Delete the budget if it exists
	if budgetID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableBudget{}, "id = ?", *budgetID).Error; err != nil {
			return err
		}
	}
	// Delete the rate limit if it exists
	if rateLimitID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
			return err
		}
	}

	// Clean up model configs scoped to this provider (and their owned budgets/rate-limits).
	if err := s.deleteModelConfigsWhere(ctx, txDB, "provider = ?", string(provider)); err != nil {
		return err
	}

	return nil
}

// GetProvidersConfig retrieves the provider configuration from the database.
func (s *RDBConfigStore) GetProvidersConfig(ctx context.Context) (map[schemas.ModelProvider]ProviderConfig, error) {
	var dbProviders []tables.TableProvider
	if err := s.DB().WithContext(ctx).Preload("Keys").Find(&dbProviders).Error; err != nil {
		return nil, err
	}
	if len(dbProviders) == 0 {
		// No providers in database, auto-detect from environment
		return nil, nil
	}
	processedProviders := make(map[schemas.ModelProvider]ProviderConfig)
	for _, dbProvider := range dbProviders {
		provider := schemas.ModelProvider(dbProvider.Name)
		// Convert database keys to schemas.Key
		keys := make([]schemas.Key, len(dbProvider.Keys))
		for i, dbKey := range dbProvider.Keys {
			keys[i] = schemaKeyFromTableKey(dbKey)
		}
		providerConfig := ProviderConfig{
			Keys:                     keys,
			NetworkConfig:            dbProvider.NetworkConfig,
			ConcurrencyAndBufferSize: dbProvider.ConcurrencyAndBufferSize,
			ProxyConfig:              dbProvider.ProxyConfig,
			SendBackRawRequest:       dbProvider.SendBackRawRequest,
			SendBackRawResponse:      dbProvider.SendBackRawResponse,
			StoreRawRequestResponse:  dbProvider.StoreRawRequestResponse,
			IgnoreProviderCost:       dbProvider.IgnoreProviderCost,
			RawRequestResponseMode:   schemas.RawRequestResponseMode(dbProvider.RawRequestResponseMode),
			CustomProviderConfig:     dbProvider.CustomProviderConfig,
			OpenAIConfig:             dbProvider.OpenAIConfig,
			SafeguardsClassifier:     dbProvider.SafeguardsClassifier,
			PromptCache:              dbProvider.PromptCache,
			InjectedTools:            dbProvider.InjectedTools,
			Passthrough:              dbProvider.Passthrough,
			OnClientDisconnect:       dbProvider.OnClientDisconnect,
			ConfigHash:               dbProvider.ConfigHash,
			Status:                   dbProvider.Status,
			Description:              dbProvider.Description,
		}
		processedProviders[provider] = providerConfig
	}
	return processedProviders, nil
}

// GetProviderConfig retrieves the provider configuration from the database.
func (s *RDBConfigStore) GetProviderConfig(ctx context.Context, provider schemas.ModelProvider) (*ProviderConfig, error) {
	var dbProvider tables.TableProvider
	if err := s.DB().WithContext(ctx).Preload("Keys").Where("name = ?", string(provider)).First(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	keys := make([]schemas.Key, len(dbProvider.Keys))
	for i, dbKey := range dbProvider.Keys {
		keys[i] = schemaKeyFromTableKey(dbKey)
	}
	return &ProviderConfig{
		Keys:                     keys,
		NetworkConfig:            dbProvider.NetworkConfig,
		ConcurrencyAndBufferSize: dbProvider.ConcurrencyAndBufferSize,
		ProxyConfig:              dbProvider.ProxyConfig,
		SendBackRawRequest:       dbProvider.SendBackRawRequest,
		SendBackRawResponse:      dbProvider.SendBackRawResponse,
		StoreRawRequestResponse:  dbProvider.StoreRawRequestResponse,
		IgnoreProviderCost:       dbProvider.IgnoreProviderCost,
		RawRequestResponseMode:   schemas.RawRequestResponseMode(dbProvider.RawRequestResponseMode),
		CustomProviderConfig:     dbProvider.CustomProviderConfig,
		OpenAIConfig:             dbProvider.OpenAIConfig,
		SafeguardsClassifier:     dbProvider.SafeguardsClassifier,
		PromptCache:              dbProvider.PromptCache,
		InjectedTools:            dbProvider.InjectedTools,
		Passthrough:              dbProvider.Passthrough,
		OnClientDisconnect:       dbProvider.OnClientDisconnect,
		ConfigHash:               dbProvider.ConfigHash,
		Status:                   dbProvider.Status,
		Description:              dbProvider.Description,
	}, nil
}

// GetProviderKeys retrieves all keys for a provider ordered by creation time.
func (s *RDBConfigStore) GetProviderKeys(ctx context.Context, provider schemas.ModelProvider) ([]schemas.Key, error) {
	var dbKeys []tables.TableKey
	result := s.DB().WithContext(ctx).
		Table("config_providers").
		Select("config_keys.*").
		Joins("LEFT JOIN config_keys ON config_keys.provider_id = config_providers.id").
		Where("config_providers.name = ?", string(provider)).
		Order("config_keys.created_at ASC").
		Scan(&dbKeys)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, ErrNotFound
	}
	if len(dbKeys) == 1 && dbKeys[0].ID == 0 && dbKeys[0].KeyID == "" {
		return []schemas.Key{}, nil
	}

	keys := make([]schemas.Key, 0, len(dbKeys))
	for _, dbKey := range dbKeys {
		if dbKey.ID == 0 && dbKey.KeyID == "" {
			continue
		}
		if err := dbKey.AfterFind(nil); err != nil {
			return nil, err
		}
		keys = append(keys, schemaKeyFromTableKey(dbKey))
	}

	return keys, nil
}

func (s *RDBConfigStore) getProviderKeyByName(ctx context.Context, txDB *gorm.DB, provider schemas.ModelProvider, keyID string) (*tables.TableKey, error) {
	var dbKey tables.TableKey
	if err := dbForUpdate(txDB.WithContext(ctx)).
		Table("config_keys").
		Select("config_keys.*").
		Joins("JOIN config_providers ON config_providers.id = config_keys.provider_id").
		Where("config_providers.name = ? AND config_keys.key_id = ?", string(provider), keyID).
		First(&dbKey).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &dbKey, nil
}

// GetProviderKey retrieves a single key for a provider.
func (s *RDBConfigStore) GetProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string) (*schemas.Key, error) {
	dbKey, err := s.getProviderKeyByName(ctx, s.DB(), provider, keyID)
	if err != nil {
		return nil, err
	}

	key := schemaKeyFromTableKey(*dbKey)
	return &key, nil
}

// CreateProviderKey creates a new key for an existing provider.
func (s *RDBConfigStore) CreateProviderKey(ctx context.Context, provider schemas.ModelProvider, key schemas.Key, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.CreateProviderKey(ctx, provider, key, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]
	var dbProvider tables.TableProvider
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("name = ?", string(provider)).First(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	dbKey, err := tableKeyFromSchemaKey(dbProvider, key)
	if err != nil {
		return err
	}
	if err := txDB.WithContext(ctx).Create(&dbKey).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateProviderKey updates a single key for an existing provider.
func (s *RDBConfigStore) UpdateProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string, key schemas.Key, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateProviderKey(ctx, provider, keyID, key, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]

	existingKey, err := s.getProviderKeyByName(ctx, txDB, provider, keyID)
	if err != nil {
		return err
	}

	dbKey, err := tableKeyFromSchemaKey(tables.TableProvider{
		ID:   existingKey.ProviderID,
		Name: existingKey.Provider,
	}, key)
	if err != nil {
		return err
	}
	dbKey.ID = existingKey.ID
	dbKey.KeyID = existingKey.KeyID
	dbKey.ProviderID = existingKey.ProviderID
	dbKey.Provider = existingKey.Provider
	dbKey.ConfigHash = existingKey.ConfigHash
	dbKey.EncryptionStatus = existingKey.EncryptionStatus
	dbKey.CreatedAt = existingKey.CreatedAt // Preserve original creation timestamp

	if err := txDB.WithContext(ctx).Save(&dbKey).Error; err != nil {
		return s.parseGormError(err)
	}

	return nil
}

// DeleteProviderKey deletes a single key for an existing provider.
func (s *RDBConfigStore) DeleteProviderKey(ctx context.Context, provider schemas.ModelProvider, keyID string, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteProviderKey(ctx, provider, keyID, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]

	var dbProvider tables.TableProvider
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("name = ?", string(provider)).First(&dbProvider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	var dbKey tables.TableKey
	if err := dbForUpdate(txDB.WithContext(ctx)).
		Where("provider_id = ? AND key_id = ?", dbProvider.ID, keyID).
		First(&dbKey).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := txDB.WithContext(ctx).
		Table("governance_virtual_key_provider_config_keys").
		Where("table_key_id = ?", dbKey.ID).
		Delete(nil).Error; err != nil {
		return err
	}

	result := txDB.WithContext(ctx).Delete(&dbKey)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

// GetProviders retrieves all providers from the database with their governance relationships.
func (s *RDBConfigStore) GetProviders(ctx context.Context) ([]tables.TableProvider, error) {
	var providers []tables.TableProvider
	if err := s.DB().WithContext(ctx).Preload("Budget").Preload("RateLimit").Find(&providers).Error; err != nil {
		return nil, err
	}
	return providers, nil
}

// GetProvider retrieves a provider by name from the database with governance relationships.
func (s *RDBConfigStore) GetProvider(ctx context.Context, provider schemas.ModelProvider) (*tables.TableProvider, error) {
	var providerInfo tables.TableProvider
	if err := s.DB().WithContext(ctx).Preload("Budget").Preload("RateLimit").Where("name = ?", string(provider)).First(&providerInfo).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &providerInfo, nil
}

// GetProviderByName retrieves a provider by name from the database with governance relationships.
func (s *RDBConfigStore) GetProviderByName(ctx context.Context, name string) (*tables.TableProvider, error) {
	var provider tables.TableProvider
	if err := s.DB().WithContext(ctx).Preload("Budget").Preload("RateLimit").Where("name = ?", name).First(&provider).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &provider, nil
}

// UpdateStatus updates the status for either a key or provider.
// - If keyID is non-empty: updates the key's status (for keyed providers)
// - If keyID is empty and provider is non-empty: updates the provider's status (for keyless providers)
func (s *RDBConfigStore) UpdateStatus(ctx context.Context, provider schemas.ModelProvider, keyID string, status, description string) error {
	// Update key-level status (for keyed providers)
	if keyID != "" {
		result := s.DB().WithContext(ctx).
			Model(&tables.TableKey{}).
			Where("key_id = ?", keyID).
			Updates(map[string]interface{}{
				"status":      status,
				"description": description,
			})
		if result.Error != nil {
			return s.parseGormError(result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	}

	// Update provider-level status (for keyless providers)
	if provider != "" {
		result := s.DB().WithContext(ctx).
			Model(&tables.TableProvider{}).
			Where("name = ?", string(provider)).
			Updates(map[string]interface{}{
				"status":      status,
				"description": description,
			})
		if result.Error != nil {
			return s.parseGormError(result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	}

	return fmt.Errorf("either keyID or provider must be non-empty")
}

// GetMCPConfig retrieves the MCP configuration from the database.
func (s *RDBConfigStore) GetMCPConfig(ctx context.Context) (*schemas.MCPConfig, error) {
	var dbMCPClients []tables.TableMCPClient
	// Get all MCP clients
	if err := s.DB().WithContext(ctx).Find(&dbMCPClients).Error; err != nil {
		return nil, err
	}
	var clientConfig tables.TableClientConfig
	if err := s.DB().WithContext(ctx).First(&clientConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Return MCP config with default ToolManagerConfig if no client config exists
			// This will never happen, but just in case.
			clientConfigs := make([]*schemas.MCPClientConfig, len(dbMCPClients))
			for i, dbClient := range dbMCPClients {
				clientConfigs[i] = &schemas.MCPClientConfig{
					ID:                     dbClient.ClientID,
					Name:                   dbClient.Name,
					Description:            dbClient.Description,
					EndpointSlug:           dbClient.EndpointSlug,
					IsCodeModeClient:       dbClient.IsCodeModeClient,
					ServerTypeOnSlug:       dbClient.ServerTypeOnSlug,
					LastUserCredential:     dbClient.LastUserCredential,
					ConnectionType:         schemas.MCPConnectionType(dbClient.ConnectionType),
					ConnectionString:       dbClient.ConnectionString,
					StdioConfig:            dbClient.StdioConfig,
					TLSConfig:              dbClient.TLSConfig,
					AuthType:               schemas.MCPAuthType(dbClient.AuthType),
					OauthConfigID:          dbClient.OauthConfigID,
					ToolsToExecute:         dbClient.ToolsToExecute,
					ToolsToAutoExecute:     dbClient.ToolsToAutoExecute,
					PromptsToExpose:        dbClient.PromptsToExpose,
					ResourcesToExpose:      dbClient.ResourcesToExpose,
					Headers:                dbClient.Headers,
					AllowedExtraHeaders:    dbClient.AllowedExtraHeaders,
					IsPingAvailable:        dbClient.IsPingAvailable,
					NeedsSessionStickiness: dbClient.NeedsSessionStickiness,
					RequirePublicTarget:    dbClient.RequirePublicTarget,
					PerUserDiscovery:       dbClient.PerUserDiscovery,
					PendingVerification:    dbClient.AwaitsAdminVerification(),
					ToolSyncInterval:       time.Duration(dbClient.ToolSyncInterval) * time.Second,
					MaxProtocolVersion:     dbClient.MaxProtocolVersion,
					ToolExecutionTimeout:   time.Duration(dbClient.ToolExecutionTimeout) * time.Second,
					MaxInstructionsLength:  dbClient.MaxInstructionsLength,
					ToolPricing:            dbClient.ToolPricing,
					AllowByDefault:         dbClient.AllowByDefault,
					Disabled:               dbClient.Disabled,
					DiscoveredTools:        dbClient.DiscoveredTools,
					DiscoveredInstructions: dbClient.DiscoveredInstructions,
					PerUserHeaderKeys:      dbClient.PerUserHeaderKeys,
					TokenExchange:          dbClient.TokenExchange,
					ClientCredentials:      dbClient.ClientCredentials,
					AWSSigV4:               dbClient.AWSSigV4,
					PendingOAuthConfig:     dbClient.PendingOAuthConfig,
					OpenAPIConfig:          dbClient.OpenAPIConfig,
					// ConfigHash must round-trip so config-file reconciliation
					// can compare the stored hash against the file hash; an
					// empty hash reads as "changed" and re-syncs every client
					// on every boot, clobbering server-side auth state.
					ConfigHash: dbClient.ConfigHash,

					DiscoveredResources:         dbClient.DiscoveredResources,
					DiscoveredResourceTemplates: dbClient.DiscoveredResourceTemplates,
					DiscoveredPrompts:           dbClient.DiscoveredPrompts,
				}
			}
			return &schemas.MCPConfig{
				ClientConfigs: clientConfigs,
				ToolManagerConfig: &schemas.MCPToolManagerConfig{
					ToolExecutionTimeout: schemas.Duration(30 * time.Second), // default from TableClientConfig
					MaxAgentDepth:        10,                                 // default from TableClientConfig
				},
			}, nil
		}
		return nil, err
	}
	toolManagerConfig := schemas.MCPToolManagerConfig{
		ToolExecutionTimeout:     schemas.Duration(time.Duration(clientConfig.MCPToolExecutionTimeout) * time.Second),
		MaxAgentDepth:            clientConfig.MCPAgentDepth,
		MaxInstructionsPerClient: clientConfig.MCPMaxInstructionsPerClient,
		MaxInstructionsTotal:     clientConfig.MCPMaxInstructionsTotal,
		CodeModeLimits:           clientConfig.MCPCodeModeLimits,
		OAuthPrivateAllowlist:    clientConfig.MCPOAuthPrivateAllowlist,
		CodeModeBindingLevel:     schemas.CodeModeBindingLevel(clientConfig.MCPCodeModeBindingLevel),
		DisableAutoToolInject:    clientConfig.MCPDisableAutoToolInject,
	}
	clientConfigs := make([]*schemas.MCPClientConfig, len(dbMCPClients))
	for i, dbClient := range dbMCPClients {
		clientConfigs[i] = &schemas.MCPClientConfig{
			ID:                     dbClient.ClientID,
			Name:                   dbClient.Name,
			Description:            dbClient.Description,
			EndpointSlug:           dbClient.EndpointSlug,
			IsCodeModeClient:       dbClient.IsCodeModeClient,
			ServerTypeOnSlug:       dbClient.ServerTypeOnSlug,
			LastUserCredential:     dbClient.LastUserCredential,
			ConnectionType:         schemas.MCPConnectionType(dbClient.ConnectionType),
			ConnectionString:       dbClient.ConnectionString,
			StdioConfig:            dbClient.StdioConfig,
			TLSConfig:              dbClient.TLSConfig,
			AuthType:               schemas.MCPAuthType(dbClient.AuthType),
			OauthConfigID:          dbClient.OauthConfigID,
			ToolsToExecute:         dbClient.ToolsToExecute,
			ToolsToAutoExecute:     dbClient.ToolsToAutoExecute,
			PromptsToExpose:        dbClient.PromptsToExpose,
			ResourcesToExpose:      dbClient.ResourcesToExpose,
			Headers:                dbClient.Headers,
			AllowedExtraHeaders:    dbClient.AllowedExtraHeaders,
			IsPingAvailable:        dbClient.IsPingAvailable,
			NeedsSessionStickiness: dbClient.NeedsSessionStickiness,
			RequirePublicTarget:    dbClient.RequirePublicTarget,
			PerUserDiscovery:       dbClient.PerUserDiscovery,
			PendingVerification:    dbClient.AwaitsAdminVerification(),
			ToolSyncInterval:       time.Duration(dbClient.ToolSyncInterval) * time.Second,
			MaxProtocolVersion:     dbClient.MaxProtocolVersion,
			ToolExecutionTimeout:   time.Duration(dbClient.ToolExecutionTimeout) * time.Second,
			MaxInstructionsLength:  dbClient.MaxInstructionsLength,
			AllowByDefault:         dbClient.AllowByDefault,
			Disabled:               dbClient.Disabled,
			ToolPricing:            dbClient.ToolPricing,
			DiscoveredTools:        dbClient.DiscoveredTools,
			DiscoveredInstructions: dbClient.DiscoveredInstructions,
			PerUserHeaderKeys:      dbClient.PerUserHeaderKeys,
			TokenExchange:          dbClient.TokenExchange,
			ClientCredentials:      dbClient.ClientCredentials,
			AWSSigV4:               dbClient.AWSSigV4,
			PendingOAuthConfig:     dbClient.PendingOAuthConfig,
			OpenAPIConfig:          dbClient.OpenAPIConfig,
			// ConfigHash must round-trip so config-file reconciliation can
			// compare the stored hash against the file hash; an empty hash
			// reads as "changed" and re-syncs every client on every boot,
			// clobbering server-side auth state.
			ConfigHash: dbClient.ConfigHash,

			DiscoveredResources:         dbClient.DiscoveredResources,
			DiscoveredResourceTemplates: dbClient.DiscoveredResourceTemplates,
			DiscoveredPrompts:           dbClient.DiscoveredPrompts,
		}
	}
	return &schemas.MCPConfig{
		ClientConfigs:     clientConfigs,
		ToolManagerConfig: &toolManagerConfig,
		// The global tool sync interval is stored in minutes on the client
		// config row. Without carrying it here, a boot with no mcp section in
		// config.json would hand bifrost.Init a zero and the checkers would
		// silently fall back to the built-in default.
		ToolSyncInterval:         time.Duration(clientConfig.MCPToolSyncInterval) * time.Minute,
		MaxProtocolVersion:       clientConfig.MCPMaxProtocolVersion,
		ServerMaxProtocolVersion: clientConfig.MCPServerMaxProtocolVersion,
	}, nil
}

// GetMCPClientsPaginated retrieves MCP clients with pagination and optional search.
func (s *RDBConfigStore) GetMCPClientsPaginated(ctx context.Context, params MCPClientsQueryParams) ([]tables.TableMCPClient, int64, error) {
	baseQuery := s.DB().WithContext(ctx).Model(&tables.TableMCPClient{})

	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(name) LIKE ?", search)
	}
	if params.ClientID != "" {
		baseQuery = baseQuery.Where("client_id = ?", params.ClientID)
	}
	if len(params.ConnectionTypes) > 0 {
		baseQuery = baseQuery.Where("connection_type IN ?", params.ConnectionTypes)
	}
	if len(params.AuthTypes) > 0 {
		baseQuery = baseQuery.Where("auth_type IN ?", params.AuthTypes)
	}
	if params.IsCodeModeClient != nil {
		baseQuery = baseQuery.Where("is_code_mode_client = ?", *params.IsCodeModeClient)
	}
	if params.Disabled != nil {
		baseQuery = baseQuery.Where("disabled = ?", *params.Disabled)
	}
	// Runtime state filter, resolved by the caller into a connected-id set.
	if params.StateInclude != nil {
		if *params.StateInclude {
			// connected: must be in the connected set. An empty set (nothing
			// connected) yields IN (NULL) → matches no rows, which is correct.
			baseQuery = baseQuery.Where("client_id IN ?", params.StateClientIDs)
		} else if len(params.StateClientIDs) > 0 {
			// disconnected: everything not currently connected. An empty
			// connected set means all rows are disconnected → no constraint.
			baseQuery = baseQuery.Where("client_id NOT IN ?", params.StateClientIDs)
		}
	}
	// VK access filter: OR the allowed-by-default flag with an explicit-assignment
	// subquery over the VK⇄MCP join table (matched on the numeric primary key).
	if params.OnlyAllowedByDefault || len(params.VirtualKeyIDs) > 0 {
		var assignedSub *gorm.DB
		if len(params.VirtualKeyIDs) > 0 {
			assignedSub = s.DB().WithContext(ctx).
				Model(&tables.TableVirtualKeyMCPConfig{}).
				Select("mcp_client_id").
				Where("virtual_key_id IN ?", params.VirtualKeyIDs)
		}
		switch {
		case params.OnlyAllowedByDefault && assignedSub != nil:
			baseQuery = baseQuery.Where(
				s.DB().Where("allow_on_all_virtual_keys = ?", true).Or("id IN (?)", assignedSub),
			)
		case params.OnlyAllowedByDefault:
			baseQuery = baseQuery.Where("allow_on_all_virtual_keys = ?", true)
		default:
			baseQuery = baseQuery.Where("id IN (?)", assignedSub)
		}
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset

	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}

	if offset < 0 {
		offset = 0
	}

	var clients []tables.TableMCPClient
	if err := baseQuery.
		Order("created_at ASC, client_id ASC").
		Offset(offset).
		Limit(limit).
		Find(&clients).Error; err != nil {
		return nil, 0, err
	}
	return clients, totalCount, nil
}

// mcpLibrarySortColumns whitelists the columns the MCP library list endpoint
// may sort by. Restricting to a fixed set keeps the ORDER BY clause free of
// caller-supplied identifiers.
var mcpLibrarySortColumns = map[string]string{
	"name":       "name",
	"category":   "category",
	"publisher":  "publisher",
	"created_at": "created_at",
	"updated_at": "updated_at",
}

// GetMCPLibraryPaginated retrieves MCP library catalog entries with optional
// search, filtering, sorting, and pagination. Returns the page of rows and the
// total count matching the filters (before pagination).
func (s *RDBConfigStore) GetMCPLibraryPaginated(ctx context.Context, params MCPLibraryQueryParams) ([]tables.TableMCPLibrary, int64, error) {
	baseQuery := s.DB().WithContext(ctx).Model(&tables.TableMCPLibrary{}).Where("deleted_at IS NULL")

	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where(
			"LOWER(name) LIKE ? OR LOWER(description) LIKE ? OR LOWER(publisher) LIKE ?",
			search, search, search,
		)
	}
	if len(params.Categories) > 0 {
		baseQuery = baseQuery.Where("category IN ?", params.Categories)
	}
	if len(params.ConnectionTypes) > 0 {
		baseQuery = baseQuery.Where("connection_type IN ?", params.ConnectionTypes)
	}
	if len(params.AuthTypes) > 0 {
		baseQuery = baseQuery.Where("auth_type IN ?", params.AuthTypes)
	}
	// Tags are stored as a JSON-encoded array string; match rows whose JSON
	// contains any requested tag as a quoted token. This is a substring match
	// over the serialized array, which is sufficient for the catalog's small,
	// well-formed tag values and avoids a DB-specific JSON operator. LIKE
	// metacharacters in the tag are escaped (with an explicit ESCAPE clause) so
	// a tag containing % or _ matches literally instead of as a wildcard.
	likeEscaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	for _, tag := range params.Tags {
		if tag == "" {
			continue
		}
		escapedTag := likeEscaper.Replace(tag)
		baseQuery = baseQuery.Where(`tags LIKE ? ESCAPE '\'`, `%"`+escapedTag+`"%`)
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	sortColumn := "name"
	if col, ok := mcpLibrarySortColumns[params.SortBy]; ok {
		sortColumn = col
	}
	dir := "ASC"
	if strings.EqualFold(params.Order, "desc") {
		dir = "DESC"
	}
	// id as a stable tiebreaker so paging is deterministic across equal keys.
	orderClause := fmt.Sprintf("%s %s, id ASC", sortColumn, dir)

	var entries []tables.TableMCPLibrary
	if err := baseQuery.
		Order(orderClause).
		Offset(offset).
		Limit(limit).
		Find(&entries).Error; err != nil {
		return nil, 0, err
	}
	return entries, totalCount, nil
}

// GetMCPLibraryFilterData returns the distinct facet values for the MCP library
// filter sidebar: categories, connection types, auth types, and tags. Empty
// values are skipped. Tags are stored as JSON arrays, so they are decoded and
// unioned in Go rather than via a DB-specific JSON operator.
func (s *RDBConfigStore) GetMCPLibraryFilterData(ctx context.Context) (*MCPLibraryFilterData, error) {
	db := s.DB().WithContext(ctx)
	result := &MCPLibraryFilterData{
		Categories:      []string{},
		ConnectionTypes: []string{},
		AuthTypes:       []string{},
		Tags:            []string{},
	}

	distinct := func(column string, dst *[]string) error {
		var values []string
		if err := db.Model(&tables.TableMCPLibrary{}).
			Distinct(column).
			Where("deleted_at IS NULL").
			Where(column+" IS NOT NULL AND "+column+" != ?", "").
			Order(column+" ASC").
			Pluck(column, &values).Error; err != nil {
			return err
		}
		*dst = append(*dst, values...)
		return nil
	}

	if err := distinct("category", &result.Categories); err != nil {
		return nil, err
	}
	if err := distinct("connection_type", &result.ConnectionTypes); err != nil {
		return nil, err
	}
	if err := distinct("auth_type", &result.AuthTypes); err != nil {
		return nil, err
	}

	// Tags: gather distinct JSON blobs, decode, and union the values.
	var tagBlobs []string
	if err := db.Model(&tables.TableMCPLibrary{}).
		Distinct("tags").
		Where("deleted_at IS NULL").
		Where("tags IS NOT NULL AND tags != ?", "").
		Pluck("tags", &tagBlobs).Error; err != nil {
		return nil, err
	}
	tagSet := make(map[string]struct{})
	for _, blob := range tagBlobs {
		var tags []string
		if err := json.Unmarshal([]byte(blob), &tags); err != nil {
			continue // skip malformed blobs rather than failing the whole request
		}
		for _, tag := range tags {
			if tag == "" {
				continue
			}
			tagSet[tag] = struct{}{}
		}
	}
	for tag := range tagSet {
		result.Tags = append(result.Tags, tag)
	}
	sort.Strings(result.Tags)

	return result, nil
}

// mcpLibrarySyncUpdateColumns enumerates the columns the MCP library sync may
// overwrite on conflict. The list is explicit (not UpdateAll) so id/created_at
// are preserved and any future editorial-only columns can be excluded.
var mcpLibrarySyncUpdateColumns = []string{
	"name",
	"description",
	"category",
	"connection_type",
	"connection_url",
	"stdio_config",
	"auth_type",
	"required_header_keys",
	"icon_url",
	"docs_url",
	"publisher",
	"tags",
	"metadata",
	"updated_at",
}

// UpsertMCPLibraryEntry creates or updates an MCP library catalog row, keyed by
// the unique slug. Mirrors UpsertModelPrices: a single atomic ON CONFLICT
// statement so concurrent syncs across nodes don't deadlock.
func (s *RDBConfigStore) UpsertMCPLibraryEntry(ctx context.Context, entry *tables.TableMCPLibrary, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "slug"}},
		DoUpdates: clause.AssignmentColumns(mcpLibrarySyncUpdateColumns),
		// Atomically protect custom/tombstoned rows: only overwrite an existing
		// row if it is still a live remote row. This closes the TOCTOU race where
		// a row turns custom or is soft-deleted between the snapshot taken by
		// GetProtectedMCPLibrarySlugs and this upsert. INSERTs are unaffected.
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Expr{SQL: "mcp_library.source = 'remote' AND mcp_library.deleted_at IS NULL"},
		}},
	}).Create(entry).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// CreateCustomMCPLibraryEntry inserts an org-internal ("custom") library row.
// Source is forced to "custom" regardless of what the caller passed. A deleted
// (tombstoned) row with the same slug is replaced, so deleting an entry frees
// its name; the custom row still keeps the remote sync off that slug. The
// unique slug index prevents duplicates of a live row; parseGormError maps that
// to ErrAlreadyExists.
func (s *RDBConfigStore) CreateCustomMCPLibraryEntry(ctx context.Context, entry *tables.TableMCPLibrary) error {
	entry.Source = "custom"
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("slug = ? AND deleted_at IS NOT NULL", entry.Slug).Delete(&tables.TableMCPLibrary{}).Error; err != nil {
			return err
		}
		return tx.Create(entry).Error
	})
	if err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// SoftDeleteMCPLibraryEntry tombstones a library row by ID (sets deleted_at to
// now) so it no longer appears in listings and the remote sync respects the
// tombstone. Works on both "remote" and "custom" rows.
func (s *RDBConfigStore) SoftDeleteMCPLibraryEntry(ctx context.Context, id uint) error {
	result := s.DB().WithContext(ctx).
		Model(&tables.TableMCPLibrary{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Update("deleted_at", time.Now())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMCPLibraryEntry removes a library row by ID, branching on its source:
//   - "custom" (org-internal) rows are hard-deleted so their unique slug is
//     freed and the same server can be added again later. There is no remote
//     sync that could resurrect a custom slug, so no tombstone is needed.
//   - "remote" (synced) rows are tombstoned via SoftDeleteMCPLibraryEntry so the
//     remote sync respects the user's removal instead of recreating the row.
func (s *RDBConfigStore) DeleteMCPLibraryEntry(ctx context.Context, id uint) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var entry tables.TableMCPLibrary
		if err := tx.
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "source").
			Where("id = ? AND deleted_at IS NULL", id).
			First(&entry).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		if entry.Source != "custom" {
			result := tx.
				Model(&tables.TableMCPLibrary{}).
				Where("id = ?", id).
				Update("deleted_at", time.Now())
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return ErrNotFound
			}
			return nil
		}

		result := tx.
			Where("id = ?", id).
			Delete(&tables.TableMCPLibrary{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// GetProtectedMCPLibrarySlugs returns the slugs the remote sync must skip:
// custom rows (any source != "remote") and soft-deleted rows (deleted_at set).
func (s *RDBConfigStore) GetProtectedMCPLibrarySlugs(ctx context.Context) ([]string, error) {
	var slugs []string
	if err := s.DB().WithContext(ctx).
		Model(&tables.TableMCPLibrary{}).
		Where("source != 'remote' OR deleted_at IS NOT NULL").
		Pluck("slug", &slugs).Error; err != nil {
		return nil, err
	}
	return slugs, nil
}

func (s *RDBConfigStore) GetMCPClientByID(ctx context.Context, id string) (*tables.TableMCPClient, error) {
	var mcpClient tables.TableMCPClient
	if err := s.DB().WithContext(ctx).Where("client_id = ?", id).First(&mcpClient).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &mcpClient, nil
}

// GetMCPClientConfigByID retrieves an MCP client by ID and converts it to a schemas.MCPClientConfig.
// Unlike GetMCPClientByID, this includes DiscoveredTools.
func (s *RDBConfigStore) GetMCPClientConfigByID(ctx context.Context, id string) (*schemas.MCPClientConfig, error) {
	dbClient, err := s.GetMCPClientByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return &schemas.MCPClientConfig{
		ID:                     dbClient.ClientID,
		Name:                   dbClient.Name,
		Description:            dbClient.Description,
		EndpointSlug:           dbClient.EndpointSlug,
		IsCodeModeClient:       dbClient.IsCodeModeClient,
		ServerTypeOnSlug:       dbClient.ServerTypeOnSlug,
		LastUserCredential:     dbClient.LastUserCredential,
		ConnectionType:         schemas.MCPConnectionType(dbClient.ConnectionType),
		ConnectionString:       dbClient.ConnectionString,
		StdioConfig:            dbClient.StdioConfig,
		TLSConfig:              dbClient.TLSConfig,
		AuthType:               schemas.MCPAuthType(dbClient.AuthType),
		OauthConfigID:          dbClient.OauthConfigID,
		ToolsToExecute:         dbClient.ToolsToExecute,
		ToolsToAutoExecute:     dbClient.ToolsToAutoExecute,
		PromptsToExpose:        dbClient.PromptsToExpose,
		ResourcesToExpose:      dbClient.ResourcesToExpose,
		Headers:                dbClient.Headers,
		AllowedExtraHeaders:    dbClient.AllowedExtraHeaders,
		IsPingAvailable:        dbClient.IsPingAvailable,
		NeedsSessionStickiness: dbClient.NeedsSessionStickiness,
		RequirePublicTarget:    dbClient.RequirePublicTarget,
		PerUserDiscovery:       dbClient.PerUserDiscovery,
		PendingVerification:    dbClient.AwaitsAdminVerification(),
		ToolSyncInterval:       time.Duration(dbClient.ToolSyncInterval) * time.Second,
		MaxProtocolVersion:     dbClient.MaxProtocolVersion,
		ToolExecutionTimeout:   time.Duration(dbClient.ToolExecutionTimeout) * time.Second,
		MaxInstructionsLength:  dbClient.MaxInstructionsLength,
		AllowByDefault:         dbClient.AllowByDefault,
		Disabled:               dbClient.Disabled,
		ToolPricing:            dbClient.ToolPricing,
		DiscoveredTools:        dbClient.DiscoveredTools,
		DiscoveredInstructions: dbClient.DiscoveredInstructions,
		PerUserHeaderKeys:      dbClient.PerUserHeaderKeys,
		TokenExchange:          dbClient.TokenExchange,
		ClientCredentials:      dbClient.ClientCredentials,
		AWSSigV4:               dbClient.AWSSigV4,
		PendingOAuthConfig:     dbClient.PendingOAuthConfig,
		OpenAPIConfig:          dbClient.OpenAPIConfig,

		DiscoveredResources:         dbClient.DiscoveredResources,
		DiscoveredResourceTemplates: dbClient.DiscoveredResourceTemplates,
		DiscoveredPrompts:           dbClient.DiscoveredPrompts,
	}, nil
}

// GetMCPClientByName retrieves an MCP client by name from the database.
func (s *RDBConfigStore) GetMCPClientByName(ctx context.Context, name string) (*tables.TableMCPClient, error) {
	var mcpClient tables.TableMCPClient
	if err := s.DB().WithContext(ctx).Where("name = ?", name).First(&mcpClient).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &mcpClient, nil
}

// GetMCPClientByOauthConfigID retrieves the MCP client row linked to the given
// oauth_config_id. Used by the OAuth callback to resolve config.json-originated
// pending clients, where the oauth_configs.mcp_client_config_json blob is nil
// because the MCP client row is persisted upfront in pending_verification state.
func (s *RDBConfigStore) GetMCPClientByOauthConfigID(ctx context.Context, oauthConfigID string) (*tables.TableMCPClient, error) {
	var mcpClient tables.TableMCPClient
	if err := s.DB().WithContext(ctx).Where("oauth_config_id = ?", oauthConfigID).First(&mcpClient).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &mcpClient, nil
}

// UpdateMCPClientOAuthConfigID writes only the oauth_config_id column for the
// given client. Pass nil to NULL the column. Used by the initiate-verification
// endpoint to link a freshly-initiated oauth_configs row to the persisted
// pending_verification MCP client without touching any other fields.
func (s *RDBConfigStore) UpdateMCPClientOAuthConfigID(ctx context.Context, clientID string, oauthConfigID *string) error {
	res := s.DB().WithContext(ctx).
		Model(&tables.TableMCPClient{}).
		Where("client_id = ?", clientID).
		Updates(map[string]interface{}{
			"oauth_config_id": oauthConfigID,
			"updated_at":      time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateMCPClientConfigHash moves a client's config_hash from oldHash to newHash and writes nothing else, so
// it never overwrites a concurrent edit. It reports false when the stored hash is no longer oldHash.
func (s *RDBConfigStore) UpdateMCPClientConfigHash(ctx context.Context, clientID, oldHash, newHash string) (bool, error) {
	res := s.DB().WithContext(ctx).Model(&tables.TableMCPClient{}).
		Where("client_id = ? AND config_hash = ?", clientID, oldHash).
		Update("config_hash", newHash)
	return res.RowsAffected > 0, res.Error
}

// UpdateMCPClientDiscovery writes only the discovery columns, so a background refresh never races a
// full UpdateMCPClientConfig. Empty tools, empty instructions and nil lists are written as-is.
func (s *RDBConfigStore) UpdateMCPClientDiscovery(ctx context.Context, clientID string, discovery *schemas.MCPDiscovery) error {
	if discovery == nil {
		discovery = &schemas.MCPDiscovery{}
	}
	toolsJSON, err := json.Marshal(discovery.Tools)
	if err != nil {
		return fmt.Errorf("failed to marshal discovered_tools: %w", err)
	}
	detailsJSON, err := tables.EncodeToolDetails(discovery.Tools)
	if err != nil {
		return fmt.Errorf("failed to marshal discovered tool details: %w", err)
	}
	// Same encoding the row's BeforeSave uses, so a nil list stays "" either way.
	listed := &tables.TableMCPClient{
		DiscoveredResources:         discovery.Resources,
		DiscoveredResourceTemplates: discovery.ResourceTemplates,
		DiscoveredPrompts:           discovery.Prompts,
	}
	if err := listed.EncodeDiscoveredLists(); err != nil {
		return fmt.Errorf("failed to marshal discovered resources and prompts: %w", err)
	}
	res := s.DB().WithContext(ctx).
		Model(&tables.TableMCPClient{}).
		Where("client_id = ?", clientID).
		Updates(map[string]interface{}{
			"discovered_tools_json":   string(toolsJSON),
			"discovered_instructions": discovery.Instructions,
			"updated_at":              time.Now(),

			"discovered_resources_json":          listed.DiscoveredResourcesJSON,
			"discovered_resource_templates_json": listed.DiscoveredResourceTemplatesJSON,
			"discovered_prompts_json":            listed.DiscoveredPromptsJSON,
			"discovered_tool_details_json":       detailsJSON,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearMCPClientPendingVerification records that the given client passed its
// one-time admin step: pending_verification is cleared, and with it the OAuth
// bootstrap stash an OAuth client was parked with, so the next load runs the
// normal connect path instead of parking the client in pending_verification.
func (s *RDBConfigStore) ClearMCPClientPendingVerification(ctx context.Context, clientID string) error {
	res := s.DB().WithContext(ctx).
		Model(&tables.TableMCPClient{}).
		Where("client_id = ?", clientID).
		Updates(map[string]interface{}{
			"pending_verification":      false,
			"pending_oauth_config_json": nil,
			"updated_at":                time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateMCPClientConfig creates a new MCP client configuration in the database.
func (s *RDBConfigStore) CreateMCPClientConfig(ctx context.Context, clientConfig *schemas.MCPClientConfig) error {
	// Derive the slug (caller's, else name) and reject a cross-entity collision. Immutable after create.
	// Checked before the transaction so the read isn't on the write connection (matters for SQLite tests).
	base := clientConfig.EndpointSlug
	if base == "" {
		base = clientConfig.Name
	}
	endpointSlug := Slugify(base)
	if endpointSlug == "" {
		return ErrMCPEndpointSlugInvalid
	}
	if taken, err := s.MCPEndpointSlugTaken(ctx, endpointSlug); err != nil {
		return err
	} else if taken {
		return ErrMCPEndpointSlugExists
	}
	// Write the slug back so the in-memory registration serves /mcp/<slug> without a restart.
	clientConfig.EndpointSlug = endpointSlug
	return s.DB().Transaction(func(tx *gorm.DB) error {
		// Check if a client with the same name already exists
		if _, err := s.GetMCPClientByName(ctx, clientConfig.Name); err == nil {
			return fmt.Errorf("MCP client with name %q %w", clientConfig.Name, ErrAlreadyExists)
		}
		// Create a deep copy to avoid modifying the original
		clientConfigCopy, err := deepCopy(*clientConfig)
		if err != nil {
			return err
		}
		// Create new client
		toolSyncIntervalSec, err := toolSyncIntervalDurationToStoredSeconds(clientConfigCopy.ToolSyncInterval)
		if err != nil {
			return err
		}
		toolExecutionTimeoutSec := toolExecutionTimeoutDurationToStoredSeconds(clientConfigCopy.ToolExecutionTimeout)
		dbClient := tables.TableMCPClient{
			ClientID:               clientConfigCopy.ID,
			Name:                   clientConfigCopy.Name,
			Description:            clientConfigCopy.Description,
			EndpointSlug:           endpointSlug,
			IsCodeModeClient:       clientConfigCopy.IsCodeModeClient,
			ServerTypeOnSlug:       clientConfigCopy.ServerTypeOnSlug,
			LastUserCredential:     clientConfigCopy.LastUserCredential,
			ConnectionType:         string(clientConfigCopy.ConnectionType),
			ConnectionString:       clientConfigCopy.ConnectionString,
			StdioConfig:            clientConfigCopy.StdioConfig,
			TLSConfig:              clientConfigCopy.TLSConfig,
			AuthType:               string(clientConfigCopy.AuthType),
			OauthConfigID:          clientConfigCopy.OauthConfigID,
			ToolsToExecute:         clientConfigCopy.ToolsToExecute,
			ToolsToAutoExecute:     clientConfigCopy.ToolsToAutoExecute,
			PromptsToExpose:        clientConfigCopy.PromptsToExpose,
			ResourcesToExpose:      clientConfigCopy.ResourcesToExpose,
			Headers:                clientConfigCopy.Headers,
			AllowedExtraHeaders:    clientConfigCopy.AllowedExtraHeaders,
			IsPingAvailable:        clientConfigCopy.IsPingAvailable,
			NeedsSessionStickiness: clientConfigCopy.NeedsSessionStickiness,
			RequirePublicTarget:    clientConfigCopy.RequirePublicTarget,
			PerUserDiscovery:       clientConfigCopy.PerUserDiscovery,
			// PendingVerification has json:"-" so deepCopy loses it; use original clientConfig
			PendingVerification:   clientConfig.PendingVerification,
			ToolSyncInterval:      toolSyncIntervalSec,
			MaxProtocolVersion:    clientConfigCopy.MaxProtocolVersion,
			ToolExecutionTimeout:  toolExecutionTimeoutSec,
			MaxInstructionsLength: clientConfigCopy.MaxInstructionsLength,
			AllowByDefault:        clientConfigCopy.AllowByDefault,
			// DiscoveredTools has json:"-" so deepCopy loses it; use original clientConfig
			DiscoveredTools:        clientConfig.DiscoveredTools,
			DiscoveredInstructions: clientConfig.DiscoveredInstructions,
			// PerUserHeaderKeys is the admin-declared schema for
			// MCPAuthTypePerUserHeaders. Without this copy the BeforeSave
			// hook persists an empty column, and on restart AddClient's
			// validation rejects the row (empty PerUserHeaderKeys is
			// invalid for per_user_headers), leaving the client orphaned.
			PerUserHeaderKeys:  clientConfigCopy.PerUserHeaderKeys,
			TokenExchange:      clientConfigCopy.TokenExchange,
			ClientCredentials:  clientConfigCopy.ClientCredentials,
			AWSSigV4:           clientConfigCopy.AWSSigV4,
			PendingOAuthConfig: clientConfigCopy.PendingOAuthConfig,
			OpenAPIConfig:      clientConfigCopy.OpenAPIConfig,
			Disabled:           clientConfigCopy.Disabled,
			// ConfigHash has json:"-" so deepCopy loses it; use original
			// clientConfig. Empty for dashboard-created clients; set for
			// config-file clients so the next boot's reconciliation sees
			// the row as in-sync instead of re-writing it.
			ConfigHash: clientConfig.ConfigHash,

			DiscoveredResources:         clientConfig.DiscoveredResources,
			DiscoveredResourceTemplates: clientConfig.DiscoveredResourceTemplates,
			DiscoveredPrompts:           clientConfig.DiscoveredPrompts,
		}
		if err := tx.WithContext(ctx).Create(&dbClient).Error; err != nil {
			return s.parseGormError(err)
		}
		return nil
	})
}

// marshalEncryptedJSON serialises a credential-bearing block the way
// TableMCPClient.BeforeSave does (nil -> NULL, encrypted at rest when enabled),
// for the map-based update path that bypasses GORM hooks.
func marshalEncryptedJSON[T any](cfg *T, name string) (*string, error) {
	if cfg == nil {
		return nil, nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %s: %w", name, err)
	}
	s := string(data)
	if encrypt.IsEnabled() && s != "" {
		encrypted, err := encrypt.Encrypt(s)
		if err != nil {
			return nil, fmt.Errorf("failed to encrypt mcp %s config: %w", name, err)
		}
		s = encrypted
	}
	return &s, nil
}

// marshalOpenAPIConfigColumns splits openapi_config into its spec and JSON
// columns the way TableMCPClient.BeforeSave does (JSON encrypted at rest when
// enabled, since it carries the upstream credentials), for the map-based
// update path that bypasses GORM hooks. nil -> ("", nil).
func marshalOpenAPIConfigColumns(cfg *schemas.MCPOpenAPIConfig) (string, *string, error) {
	spec, configJSON, err := tables.SplitOpenAPIConfigForStorage(cfg)
	if err != nil {
		return "", nil, err
	}
	if configJSON != nil && encrypt.IsEnabled() && *configJSON != "" {
		encrypted, err := encrypt.Encrypt(*configJSON)
		if err != nil {
			return "", nil, fmt.Errorf("failed to encrypt mcp openapi config: %w", err)
		}
		configJSON = &encrypted
	}
	return spec, configJSON, nil
}

// UpdateMCPClientConfig updates an existing MCP client configuration in the database.
func (s *RDBConfigStore) UpdateMCPClientConfig(ctx context.Context, id string, clientConfig *tables.TableMCPClient) error {
	return s.DB().Transaction(func(tx *gorm.DB) error {
		// Find existing client
		var existingClient tables.TableMCPClient
		if err := dbForUpdate(tx.WithContext(ctx)).Where("client_id = ?", id).First(&existingClient).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("MCP client with id '%s' %w", id, ErrNotFound)
			}
			return err
		}

		// Create a deep copy to avoid modifying the original
		clientConfigCopy, err := deepCopy(clientConfig)
		if err != nil {
			return err
		}

		// Serialize the virtual fields to JSON before updating
		// This is normally done in BeforeSave hook, but we need to do it manually for map updates
		// Normalize nil slices/maps to avoid storing JSON "null"
		if clientConfigCopy.ToolsToExecute == nil {
			clientConfigCopy.ToolsToExecute = []string{}
		}
		toolsToExecuteJSON, err := json.Marshal(clientConfigCopy.ToolsToExecute)
		if err != nil {
			return fmt.Errorf("failed to marshal tools_to_execute: %w", err)
		}
		if clientConfigCopy.ToolsToAutoExecute == nil {
			clientConfigCopy.ToolsToAutoExecute = []string{}
		}
		toolsToAutoExecuteJSON, err := json.Marshal(clientConfigCopy.ToolsToAutoExecute)
		if err != nil {
			return fmt.Errorf("failed to marshal tools_to_auto_execute: %w", err)
		}
		promptsToExposeJSON, err := tables.EncodeExposeList("prompts_to_expose", clientConfigCopy.PromptsToExpose)
		if err != nil {
			return err
		}
		resourcesToExposeJSON, err := tables.EncodeExposeList("resources_to_expose", clientConfigCopy.ResourcesToExpose)
		if err != nil {
			return err
		}
		// Serialize headers to map[string]string matching BeforeSave logic
		headersToSerialize := make(map[string]string)
		if clientConfigCopy.Headers != nil {
			for key, value := range clientConfigCopy.Headers {
				if value.IsFromSecret() {
					headersToSerialize[key] = value.GetRawRef()
				} else {
					headersToSerialize[key] = value.GetValue()
				}
			}
		}
		headersJSON, err := json.Marshal(headersToSerialize)
		if err != nil {
			return fmt.Errorf("failed to marshal headers: %w", err)
		}
		if clientConfigCopy.AllowedExtraHeaders == nil {
			clientConfigCopy.AllowedExtraHeaders = []string{}
		}
		allowedExtraHeadersJSON, err := json.Marshal(clientConfigCopy.AllowedExtraHeaders)
		if err != nil {
			return fmt.Errorf("failed to marshal allowed_extra_headers: %w", err)
		}
		var stdioConfigJSON *string
		if clientConfigCopy.StdioConfig != nil {
			stdioData, marshalErr := json.Marshal(clientConfigCopy.StdioConfig)
			if marshalErr != nil {
				return fmt.Errorf("failed to marshal stdio_config: %w", marshalErr)
			}
			stdioStr := string(stdioData)
			stdioConfigJSON = &stdioStr
		}
		var tlsConfigJSON *string
		if clientConfigCopy.TLSConfig != nil {
			tlsData, marshalErr := clientConfigCopy.TLSConfig.MarshalForStorage()
			if marshalErr != nil {
				return fmt.Errorf("failed to marshal tls_config: %w", marshalErr)
			}
			tlsStr := string(tlsData)
			tlsConfigJSON = &tlsStr
		}

		if clientConfigCopy.ToolPricing == nil {
			clientConfigCopy.ToolPricing = map[string]float64{}
		}
		toolPricingJSON, err := json.Marshal(clientConfigCopy.ToolPricing)
		if err != nil {
			return fmt.Errorf("failed to marshal tool_pricing: %w", err)
		}
		discoveredToolsJSON, discoveredToolDetailsJSON := "", ""
		if clientConfig.DiscoveredTools != nil {
			data, marshalErr := json.Marshal(clientConfig.DiscoveredTools)
			if marshalErr != nil {
				return fmt.Errorf("failed to marshal discovered_tools: %w", marshalErr)
			}
			discoveredToolsJSON = string(data)
			if discoveredToolDetailsJSON, marshalErr = tables.EncodeToolDetails(clientConfig.DiscoveredTools); marshalErr != nil {
				return fmt.Errorf("failed to marshal discovered tool details: %w", marshalErr)
			}
		}
		// Mirror BeforeSave for PerUserHeaderKeys — same map-based update
		// path that bypasses GORM hooks for the other virtual fields.
		perUserHeaderKeysJSON := ""
		if clientConfig.PerUserHeaderKeys != nil {
			data, marshalErr := json.Marshal(mcputils.CanonicalizeHeaderKeys(clientConfig.PerUserHeaderKeys))
			if marshalErr != nil {
				return fmt.Errorf("failed to marshal per_user_header_keys: %w", marshalErr)
			}
			perUserHeaderKeysJSON = string(data)
		}

		headersJSONStr := string(headersJSON)
		if encrypt.IsEnabled() && headersJSONStr != "" && headersJSONStr != "{}" {
			encrypted, encErr := encrypt.Encrypt(headersJSONStr)
			if encErr != nil {
				return fmt.Errorf("failed to encrypt mcp headers: %w", encErr)
			}
			headersJSONStr = encrypted
		}

		// Update only editable fields using a map to avoid updating connection info
		// Connection info (ConnectionType, ConnectionString, StdioConfig) is read-only and should not be modified via API
		if clientConfigCopy.MaxInstructionsLength < 0 {
			return fmt.Errorf("max_instructions_length must be non-negative, got %d", clientConfigCopy.MaxInstructionsLength)
		}
		if clientConfigCopy.ToolExecutionTimeout < 0 {
			return fmt.Errorf("tool_execution_timeout must be non-negative, got %d", clientConfigCopy.ToolExecutionTimeout)
		}
		if clientConfigCopy.ToolSyncInterval < 0 {
			return fmt.Errorf("tool_sync_interval must be non-negative, got %d", clientConfigCopy.ToolSyncInterval)
		}

		updates := map[string]interface{}{
			"name":                       clientConfigCopy.Name,
			"description":                clientConfigCopy.Description,
			"is_code_mode_client":        clientConfigCopy.IsCodeModeClient,
			"server_type_on_slug":        clientConfigCopy.ServerTypeOnSlug,
			"last_user_credential":       clientConfigCopy.LastUserCredential,
			"tools_to_execute_json":      string(toolsToExecuteJSON),
			"tools_to_auto_execute_json": string(toolsToAutoExecuteJSON),
			"prompts_to_expose_json":     promptsToExposeJSON,
			"resources_to_expose_json":   resourcesToExposeJSON,
			"headers_json":               headersJSONStr,
			"allowed_extra_headers_json": string(allowedExtraHeadersJSON),
			"tool_pricing_json":          string(toolPricingJSON),
			"tool_sync_interval":         clientConfigCopy.ToolSyncInterval,
			"max_protocol_version":       clientConfigCopy.MaxProtocolVersion,
			"tool_execution_timeout":     clientConfigCopy.ToolExecutionTimeout,
			"max_instructions_length":    clientConfigCopy.MaxInstructionsLength,
			"allow_on_all_virtual_keys":  clientConfigCopy.AllowByDefault,
			"disabled":                   clientConfigCopy.Disabled,
			"updated_at":                 time.Now(),
		}
		if encrypt.IsEnabled() {
			updates["encryption_status"] = encryptionStatusEncrypted
		}
		if clientConfigCopy.OauthConfigID != nil {
			updates["oauth_config_id"] = clientConfigCopy.OauthConfigID
		}
		updates["tls_config_json"] = tlsConfigJSON
		if discoveredToolsJSON != "" {
			updates["discovered_tools_json"] = discoveredToolsJSON
			updates["discovered_tool_details_json"] = discoveredToolDetailsJSON
		}
		// Always persist PerUserHeaderKeys (empty string clears when the
		// caller is dropping all keys). Treat absent (nil) as "preserve" by
		// only writing when PerUserHeaderKeys was explicitly set on the
		// update payload.
		if clientConfig.PerUserHeaderKeys != nil {
			updates["per_user_header_keys_json"] = perUserHeaderKeysJSON
		}
		// Mirror BeforeSave for the token_exchange block: nil means
		// "preserve" on API updates (same convention as PerUserHeaderKeys).
		tokenExchangeJSON, tokenExchangeErr := marshalEncryptedJSON(clientConfig.TokenExchange, "token exchange")
		if tokenExchangeErr != nil {
			return tokenExchangeErr
		}
		if tokenExchangeJSON != nil {
			updates["token_exchange_json"] = tokenExchangeJSON
		}
		clientCredentialsJSON, clientCredentialsErr := marshalEncryptedJSON(clientConfig.ClientCredentials, "client_credentials")
		if clientCredentialsErr != nil {
			return clientCredentialsErr
		}
		if clientCredentialsJSON != nil {
			updates["client_credentials_json"] = clientCredentialsJSON
		}
		awsSigV4JSON, awsSigV4Err := marshalEncryptedJSON(clientConfig.AWSSigV4, "aws_sigv4")
		if awsSigV4Err != nil {
			return awsSigV4Err
		}
		if awsSigV4JSON != nil {
			updates["aws_sigv4_json"] = awsSigV4JSON
		}
		// openapi_config follows the same PATCH convention: nil preserves the
		// stored spec and credentials, non-nil replaces both columns.
		openAPISpec, openAPIConfigJSON, openAPIErr := marshalOpenAPIConfigColumns(clientConfig.OpenAPIConfig)
		if openAPIErr != nil {
			return openAPIErr
		}
		if openAPIConfigJSON != nil {
			updates["openapi_spec"] = openAPISpec
			updates["openapi_config_json"] = openAPIConfigJSON
		}
		// Config-file driven reconciliation passes ConfigHash. In this mode we should
		// also sync connection/auth metadata from config.json and persist the hash.
		if clientConfigCopy.ConfigHash != "" {
			connectionStringToPersist := clientConfigCopy.ConnectionString
			if encrypt.IsEnabled() && connectionStringToPersist != nil &&
				!connectionStringToPersist.IsFromSecret() && connectionStringToPersist.GetValue() != "" {
				// Mirror TableMCPClient.BeforeSave behavior for map-based Updates.
				cs := *connectionStringToPersist
				encryptedConnString, encErr := encrypt.Encrypt(cs.Val)
				if encErr != nil {
					return fmt.Errorf("failed to encrypt mcp connection string: %w", encErr)
				}
				cs.Val = encryptedConnString
				connectionStringToPersist = &cs
			}

			updates["config_hash"] = clientConfigCopy.ConfigHash
			updates["connection_type"] = clientConfigCopy.ConnectionType
			updates["connection_string"] = connectionStringToPersist
			updates["stdio_config_json"] = stdioConfigJSON
			updates["tls_config_json"] = tlsConfigJSON
			updates["auth_type"] = clientConfigCopy.AuthType
			updates["oauth_config_id"] = clientConfigCopy.OauthConfigID
			updates["per_user_header_keys_json"] = perUserHeaderKeysJSON
			// Config-file mode syncs the full auth metadata, so nil here
			// means "clear", not "preserve".
			updates["token_exchange_json"] = tokenExchangeJSON
			updates["client_credentials_json"] = clientCredentialsJSON
			updates["aws_sigv4_json"] = awsSigV4JSON
			// Mirror BeforeSave: nil → NULL; non-nil → serialised JSON,
			// encrypted at rest (the stash can carry an inline OAuth
			// client_secret).
			var pendingOAuthConfigJSON *string
			if clientConfigCopy.PendingOAuthConfig != nil {
				data, marshalErr := json.Marshal(clientConfigCopy.PendingOAuthConfig)
				if marshalErr != nil {
					return fmt.Errorf("failed to marshal pending_oauth_config: %w", marshalErr)
				}
				s := string(data)
				if encrypt.IsEnabled() && s != "" {
					encrypted, encErr := encrypt.Encrypt(s)
					if encErr != nil {
						return fmt.Errorf("failed to encrypt mcp pending oauth config: %w", encErr)
					}
					s = encrypted
				}
				pendingOAuthConfigJSON = &s
			}
			updates["pending_oauth_config_json"] = pendingOAuthConfigJSON
			// Config-file mode syncs the full connection block, so nil here
			// means "clear" for openapi_config too.
			updates["openapi_spec"] = openAPISpec
			updates["openapi_config_json"] = openAPIConfigJSON
		}

		// Only update is_ping_available if explicitly provided (non-nil)
		// This preserves the existing DB value when the request omits the field
		if clientConfigCopy.IsPingAvailable != nil {
			updates["is_ping_available"] = *clientConfigCopy.IsPingAvailable
		}

		// Only update needs_session_stickiness if explicitly provided
		// (non-nil); this preserves the existing DB value when the request
		// omits the field.
		if clientConfigCopy.NeedsSessionStickiness != nil {
			updates["needs_session_stickiness"] = *clientConfigCopy.NeedsSessionStickiness
		}

		// require_public_target only ever moves to true: it records that the
		// client was registered with no credential check, and no later update
		// (API, config.json reconciliation, or a sparse struct from a tool
		// refresh) may lift the dial-time restriction that follows from it.
		if clientConfigCopy.RequirePublicTarget {
			updates["require_public_target"] = true
		}
		// Same rule as needs_session_stickiness: only an explicit value is
		// written, so a row that leaves per_user_discovery unset keeps it.
		if clientConfigCopy.PerUserDiscovery != nil {
			updates["per_user_discovery"] = *clientConfigCopy.PerUserDiscovery
		}
		// Turning per_user_discovery on or off changes what the client keeps, in
		// this transaction so the row never says one thing while it keeps
		// another. On, it keeps no admin credential and no tools of its own: each
		// caller discovers with their own credential, which stays. Off, its
		// callers' discoveries go, and it discovers with an admin credential
		// again once an admin provides one. Either way the stored discovery goes
		// (tools, instructions, resources and prompts). On, the record of its
		// admin step is taken from what that step leaves behind (see
		// TableMCPClient.AdminStepSignalsPending), so the client stays as
		// verified as it was. Off, it goes back to its admin step: that step is
		// what gives it the admin discovery it has just lost.
		wasPerUserDiscovery := existingClient.PerUserDiscovery != nil && *existingClient.PerUserDiscovery
		if clientConfigCopy.PerUserDiscovery != nil && *clientConfigCopy.PerUserDiscovery != wasPerUserDiscovery {
			updates["pending_verification"] = existingClient.HasAdminStep()
			if *clientConfigCopy.PerUserDiscovery {
				updates["pending_verification"] = existingClient.AdminStepSignalsPending()
				if err := tx.WithContext(ctx).Where("mcp_client_id = ? AND auth_mode = ?", existingClient.ClientID, string(schemas.MCPAuthModeAdmin)).Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
					return fmt.Errorf("failed to delete the admin oauth credential of mcp client %s: %w", id, err)
				}
				if err := tx.WithContext(ctx).Where("mcp_client_id = ? AND auth_mode = ?", existingClient.ClientID, string(schemas.MCPAuthModeAdmin)).Delete(&tables.TableMCPPerUserHeaderCredential{}).Error; err != nil {
					return fmt.Errorf("failed to delete the admin header credential of mcp client %s: %w", id, err)
				}
			} else if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
				return fmt.Errorf("failed to delete the per-user discoveries of mcp client %s: %w", id, err)
			}
			updates["discovered_tools_json"] = ""
			updates["discovered_tool_details_json"] = ""
			updates["discovered_instructions"] = ""
			updates["discovered_resources_json"] = ""
			updates["discovered_resource_templates_json"] = ""
			updates["discovered_prompts_json"] = ""
		}

		if err := tx.WithContext(ctx).Model(&existingClient).Updates(updates).Error; err != nil {
			return s.parseGormError(err)
		}
		return nil
	})
}

// DeleteMCPClientConfig deletes an MCP client configuration from the database.
func (s *RDBConfigStore) DeleteMCPClientConfig(ctx context.Context, id string) error {
	return s.DB().Transaction(func(tx *gorm.DB) error {
		// Find existing client
		var existingClient tables.TableMCPClient
		if err := dbForUpdate(tx.WithContext(ctx)).Where("client_id = ?", id).First(&existingClient).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("MCP client with id '%s' %w", id, ErrNotFound)
			}
			return err
		}

		// Delete every virtual key MCP config that references this client in one
		// statement (served by idx_vk_mcp_configs_mcp_client_id). These rows own
		// nothing else and have no delete hooks, so the former per-row loop did
		// no more than this; at 100k VKs it was 100k round trips in one transaction.
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ID).Delete(&tables.TableVirtualKeyMCPConfig{}).Error; err != nil {
			return err
		}

		// Delete every mcp_oauth_tokens row for this MCP client — the shared
		// credential (auth_mode='shared') and every per-identity credential
		// (user/vk/session) alike — plus every mcp_oauth_flows row (per-user
		// AND admin-mode alike) and per-user header credentials/flows. All
		// reference mcp_client_id by the string client_id; nothing
		// auto-cascades, so we do it explicitly inside the same transaction
		// to keep cleanup atomic. Before the token-table merge this needed
		// two separate deletes (oauth_user_tokens for per-identity rows,
		// nothing at all for the shared row — the latter was a real leak);
		// now that both live in mcp_oauth_tokens, one delete by
		// mcp_client_id covers both — same reasoning applies to
		// mcp_oauth_flows now that admin-mode rows live alongside
		// per-identity ones there too.
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPPerUserHeaderCredential{}).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPPerUserHeaderFlow{}).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Where("mcp_client_id = ?", existingClient.ClientID).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
			return err
		}

		// Delete the oauth_configs row this client owns, if any.
		// OauthConfigID is effectively 1:1 with a client: every write path
		// (InitiateOAuthFlow) creates a fresh oauth_configs row and links it
		// to exactly one client (UpdateMCPClientOAuthConfigID at flow-init
		// time, or directly on create) — no code path ever points two
		// different clients at the same oauth_configs row, so deleting it
		// outright here is safe. This also closes the leak noted above: pre-
		// merge, nothing in this function ever cleaned up oauth_configs (or,
		// prior to the token-table merge, the shared oauth_tokens row it
		// pointed to via TokenID) for a deleted OAuth MCP client.
		if existingClient.OauthConfigID != nil && *existingClient.OauthConfigID != "" {
			if err := tx.WithContext(ctx).Where("id = ?", *existingClient.OauthConfigID).Delete(&tables.TableOauthConfig{}).Error; err != nil {
				return err
			}
		}

		// Delete the client. config_mcp_clients.oauth_config_id is the only
		// real DB-level FK this row carries (ON DELETE CASCADE onto
		// oauth_configs.id, not the reverse), and that row was already
		// deleted above — deleting it there may have already cascaded this
		// client row away too, in which case this is a no-op (0 rows
		// affected, not an error). Every other table cleaned up above is
		// linked only by the string client_id with no DB-level constraint,
		// which is why each needed its own explicit delete rather than
		// relying on cascades.
		return tx.WithContext(ctx).Delete(&existingClient).Error
	})
}

// GetVectorStoreConfig retrieves the vector store configuration from the database.
func (s *RDBConfigStore) GetVectorStoreConfig(ctx context.Context) (*vectorstore.Config, error) {
	var vectorStoreTableConfig tables.TableVectorStoreConfig
	if err := s.DB().WithContext(ctx).First(&vectorStoreTableConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Return default cache configuration
			return nil, nil
		}
		return nil, err
	}
	return &vectorstore.Config{
		Enabled: vectorStoreTableConfig.Enabled,
		Config:  vectorStoreTableConfig.Config,
		Type:    vectorstore.VectorStoreType(vectorStoreTableConfig.Type),
	}, nil
}

// UpdateVectorStoreConfig updates the vector store configuration in the database.
func (s *RDBConfigStore) UpdateVectorStoreConfig(ctx context.Context, config *vectorstore.Config) error {
	return s.DB().Transaction(func(tx *gorm.DB) error {
		// Delete existing cache config
		if err := tx.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.TableVectorStoreConfig{}).Error; err != nil {
			return err
		}
		jsonConfig, err := marshalToStringPtr(config.Config)
		if err != nil {
			return err
		}
		record := &tables.TableVectorStoreConfig{
			Type:    string(config.Type),
			Enabled: config.Enabled,
			Config:  jsonConfig,
		}
		// Create new cache config
		return tx.WithContext(ctx).Create(record).Error
	})
}

// GetLogsStoreConfig retrieves the logs store configuration from the database.
func (s *RDBConfigStore) GetLogsStoreConfig(ctx context.Context) (*logstore.Config, error) {
	var dbConfig tables.TableLogStoreConfig
	if err := s.DB().WithContext(ctx).First(&dbConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if dbConfig.Config == nil || *dbConfig.Config == "" {
		return &logstore.Config{Enabled: dbConfig.Enabled}, nil
	}
	var logStoreConfig logstore.Config
	if err := json.Unmarshal([]byte(*dbConfig.Config), &logStoreConfig); err != nil {
		return nil, err
	}
	return &logStoreConfig, nil
}

// UpdateLogsStoreConfig updates the logs store configuration in the database.
func (s *RDBConfigStore) UpdateLogsStoreConfig(ctx context.Context, config *logstore.Config) error {
	return s.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.TableLogStoreConfig{}).Error; err != nil {
			return err
		}
		jsonConfig, err := marshalToStringPtr(config)
		if err != nil {
			return err
		}
		record := &tables.TableLogStoreConfig{
			Enabled: config.Enabled,
			Type:    string(config.Type),
			Config:  jsonConfig,
		}
		return tx.WithContext(ctx).Create(record).Error
	})
}

// GetConfig retrieves a specific config from the database.
func (s *RDBConfigStore) GetConfig(ctx context.Context, key string) (*tables.TableGovernanceConfig, error) {
	var config tables.TableGovernanceConfig
	if err := s.DB().WithContext(ctx).First(&config, "key = ?", key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &config, nil
}

// UpdateConfig updates a specific config in the database.
func (s *RDBConfigStore) UpdateConfig(ctx context.Context, config *tables.TableGovernanceConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	return txDB.WithContext(ctx).Save(config).Error
}

// GetModelPrices retrieves all model pricing records from the database.
func (s *RDBConfigStore) GetModelPrices(ctx context.Context) ([]tables.TableModelPricing, error) {
	var modelPrices []tables.TableModelPricing
	if err := s.DB().WithContext(ctx).Find(&modelPrices).Error; err != nil {
		return nil, err
	}
	return modelPrices, nil
}

// pricingSyncUpdateColumns is the explicit set of governance_model_pricing
// columns the pricing sync is allowed to overwrite via ON CONFLICT. Mirrors
// every column on TableModelPricing except `id` (the primary key) and
// `additional_attributes` (editorial metadata that must survive sync).
// Keep this list in lockstep with the table definition in
// framework/configstore/tables/modelpricing.go.
var pricingSyncUpdateColumns = []string{
	"model",
	"base_model",
	"provider",
	"mode",
	"context_length",
	"max_input_tokens",
	"max_output_tokens",
	"architecture",
	"is_deprecated",
	// Costs - Text
	"input_cost_per_token",
	"output_cost_per_token",
	"input_cost_per_token_batches",
	"output_cost_per_token_batches",
	"input_cost_per_token_priority",
	"output_cost_per_token_priority",
	"input_cost_per_token_ultrafast",
	"output_cost_per_token_ultrafast",
	"input_cost_per_token_flex",
	"output_cost_per_token_flex",
	"input_cost_per_token_deferred",
	"output_cost_per_token_deferred",
	"input_cost_per_token_fast",
	"output_cost_per_token_fast",
	"input_cost_per_character",
	// Costs - Decisions
	"input_cost_per_token_decisions",
	"output_cost_per_token_decisions",
	// Costs - 128k Tier
	"input_cost_per_token_above_128k_tokens",
	"input_cost_per_image_above_128k_tokens",
	"input_cost_per_video_per_second_above_128k_tokens",
	"input_cost_per_audio_per_second_above_128k_tokens",
	"output_cost_per_token_above_128k_tokens",
	// Costs - 100k Tier
	"input_cost_per_token_above_100k_tokens",
	"output_cost_per_token_above_100k_tokens",
	// Costs - 200k Tier
	"input_cost_per_token_above_200k_tokens",
	"input_cost_per_token_above_200k_tokens_priority",
	"output_cost_per_token_above_200k_tokens",
	"output_cost_per_token_above_200k_tokens_priority",
	"input_cost_per_token_above_200k_tokens_deferred",
	"output_cost_per_token_above_200k_tokens_deferred",
	// Costs - 272k Tier
	"input_cost_per_token_above_272k_tokens",
	"input_cost_per_token_above_272k_tokens_priority",
	"input_cost_per_token_flex_above_272k_tokens",
	"output_cost_per_token_above_272k_tokens",
	"output_cost_per_token_above_272k_tokens_priority",
	"output_cost_per_token_flex_above_272k_tokens",
	"input_cost_per_token_above_272k_tokens_ultrafast",
	"output_cost_per_token_above_272k_tokens_ultrafast",
	// Costs - Cache
	"cache_creation_input_token_cost",
	"cache_read_input_token_cost",
	"cache_creation_input_token_cost_above_200k_tokens",
	"cache_read_input_token_cost_above_200k_tokens",
	"cache_read_input_token_cost_above_200k_tokens_priority",
	"cache_creation_input_token_cost_above_1hr",
	"cache_creation_input_token_cost_above_1hr_above_200k_tokens",
	"cache_creation_input_token_cost_above_100k_tokens",
	"cache_read_input_token_cost_above_100k_tokens",
	"cache_creation_input_token_cost_above_1hr_above_100k_tokens",
	"cache_creation_input_audio_token_cost",
	"cache_read_input_token_cost_priority",
	"cache_read_input_token_cost_ultrafast",
	"cache_read_input_token_cost_flex",
	"cache_read_input_token_cost_deferred",
	"cache_read_input_token_cost_above_200k_tokens_deferred",
	"cache_read_input_image_token_cost",
	"cache_read_input_token_cost_above_272k_tokens",
	"cache_read_input_token_cost_above_272k_tokens_priority",
	"cache_read_input_token_cost_flex_above_272k_tokens",
	"cache_read_input_token_cost_above_272k_tokens_ultrafast",
	"cache_creation_input_token_cost_above_272k_tokens",
	"cache_creation_input_token_cost_flex",
	"cache_creation_input_token_cost_flex_above_272k_tokens",
	"cache_creation_input_token_cost_priority",
	"cache_creation_input_token_cost_above_272k_tokens_priority",
	"cache_creation_input_token_cost_ultrafast",
	"cache_creation_input_token_cost_above_272k_tokens_ultrafast",
	"cache_creation_input_token_cost_fast",
	"cache_creation_input_token_cost_above_1hr_fast",
	"cache_creation_input_token_cost_above_12hr",
	"cache_creation_input_token_cost_above_12hr_above_272k_tokens",
	"cache_creation_input_token_cost_above_12hr_priority",
	"cache_creation_input_token_cost_above_12hr_above_272k_priority",
	"cache_creation_input_token_cost_above_12hr_flex",
	"cache_creation_input_token_cost_above_12hr_above_272k_flex",
	"cache_creation_input_token_cost_above_12hr_ultrafast",
	"cache_creation_input_token_cost_above_12hr_above_272k_ultrafast",
	"cache_read_input_token_cost_fast",
	"inference_geo_us_multiplier",
	"regional_processing_uplift_multiplier_us",
	"regional_processing_uplift_multiplier_eu",
	// Costs - Image
	"input_cost_per_image",
	"input_cost_per_pixel",
	"output_cost_per_image",
	"output_cost_per_pixel",
	"output_cost_per_image_premium_image",
	"output_cost_per_image_above_512_and_512_pixels",
	"output_cost_per_image_above_512x512_pixels_premium",
	"output_cost_per_image_above_1024_and_1024_pixels",
	"output_cost_per_image_above_1024x1024_pixels_premium",
	"output_cost_per_image_above_2048_and_2048_pixels",
	"output_cost_per_image_above_4096_and_4096_pixels",
	"output_cost_per_image_above_4_megapixels",
	"output_cost_per_image_above_8_megapixels",
	"output_cost_per_image_above_16_megapixels",
	"output_cost_per_image_above_32_megapixels",
	"output_cost_per_image_above_64_megapixels",
	"output_cost_per_image_low_quality",
	"output_cost_per_image_medium_quality",
	"output_cost_per_image_high_quality",
	"output_cost_per_image_auto_quality",
	"output_cost_per_image_above_1024_and_1536_pixels",
	"output_cost_per_image_above_1536_and_1024_pixels",
	"output_cost_per_image_above_1024_and_1024_pixels_low_quality",
	"output_cost_per_image_above_1024_and_1536_pixels_low_quality",
	"output_cost_per_image_above_1536_and_1024_pixels_low_quality",
	"output_cost_per_image_above_1024_and_1024_pixels_medium_quality",
	"output_cost_per_image_above_1024_and_1536_pixels_medium_quality",
	"output_cost_per_image_above_1536_and_1024_pixels_medium_quality",
	"output_cost_per_image_above_1024_and_1024_pixels_high_quality",
	"output_cost_per_image_above_1024_and_1536_pixels_high_quality",
	"output_cost_per_image_above_1536_and_1024_pixels_high_quality",
	"output_cost_per_image_above_1024x1024_pixels_standard_quality",
	"output_cost_per_image_above_1024x1536_pixels_standard_quality",
	"output_cost_per_image_above_1536x1024_pixels_standard_quality",
	"input_cost_per_image_token",
	"output_cost_per_image_token",
	// Costs - Audio/Video
	"input_cost_per_audio_token",
	"input_cost_per_audio_per_second",
	"input_cost_per_second",
	"input_cost_per_video_per_second",
	"output_cost_per_audio_token",
	"output_cost_per_video_per_second",
	"output_cost_per_second",
	"input_cost_per_token_voice_live",
	"output_cost_per_token_voice_live",
	"cache_read_input_token_cost_voice_live",
	"input_cost_per_audio_token_voice_live",
	"output_cost_per_audio_token_voice_live",
	"input_cost_per_standard_speech_audio_token_voice_live",
	"output_cost_per_standard_speech_audio_token_voice_live",
	"input_cost_per_custom_speech_audio_token_voice_live",
	"output_cost_per_custom_speech_audio_token_voice_live",
	"output_cost_per_avatar_second",
	"output_cost_per_custom_avatar_second",
	"output_cost_per_video_per_second_480p",
	"output_cost_per_video_per_second_720p",
	"output_cost_per_video_per_second_1024p",
	"output_cost_per_video_per_second_1080p",
	"output_cost_per_video_per_second_4k",
	"output_cost_per_video_token",
	// Costs - Other
	"search_context_cost_per_query",
	"web_search_cost_per_request",
	"input_cost_per_query",
	"code_interpreter_cost_per_session",
	"cost_per_request",
	// Costs - OCR
	"ocr_cost_per_page",
	"annotation_cost_per_page",
	// Costs - Time of day
	"off_peak_cost_multiplier",
	"peak_hours",
}

// UpsertModelPrices creates or updates a model pricing record in the database.
// Uses a single atomic ON CONFLICT statement to avoid deadlocks in multinode deployments
// where multiple nodes may attempt concurrent upserts for the same model on startup.
//
// The update list is intentionally explicit (pricingSyncUpdateColumns) rather
// than UpdateAll: every datasheet-sourced column is enumerated, but
// `additional_attributes` is omitted so the 24-hour pricing sync never
// overwrites editorial metadata set via UpsertModelPricingAttributes.
func (s *RDBConfigStore) UpsertModelPrices(ctx context.Context, pricing *tables.TableModelPricing, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}, {Name: "provider"}, {Name: "mode"}},
		DoUpdates: clause.AssignmentColumns(pricingSyncUpdateColumns),
	}).Create(pricing).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// pricingUpsertBatchSize bounds rows per multi-row INSERT on the PostgreSQL
// pricing-sync path, sized well under PostgreSQL's 65535 bind-parameter ceiling
// (TableModelPricing has ~76 columns, so ~860 rows would hit the limit; 500
// leaves comfortable headroom). Only PostgreSQL batches — see
// UpsertModelPricesBatch.
const pricingUpsertBatchSize = 500

// UpsertModelPricesBatch creates or updates many model pricing records with the
// same semantics as UpsertModelPrices (pricingSyncUpdateColumns only, so
// additional_attributes editorial metadata survives the sync). Callers must
// dedup by (model, provider, mode) first: a conflict target may not appear
// twice in one statement.
//
// The whole write runs in one transaction so the sync stays atomic. PostgreSQL
// uses chunked multi-row ON CONFLICT statements to cut the per-model round-trips
// that motivated batching against a remote DB. SQLite cannot batch these rows: a
// multi-row VALUES list rejects the DEFAULT keyword GORM emits for the table's
// many default:null columns ("near \"DEFAULT\": syntax error"), and its
// bind-variable ceiling is lower. SQLite is a local file, so per-row writes are
// ~free — it loops within the same transaction instead.
func (s *RDBConfigStore) UpsertModelPricesBatch(ctx context.Context, pricing []tables.TableModelPricing, tx ...*gorm.DB) error {
	if len(pricing) == 0 {
		return nil
	}
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	onConflict := clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}, {Name: "provider"}, {Name: "mode"}},
		DoUpdates: clause.AssignmentColumns(pricingSyncUpdateColumns),
	}

	return db.Transaction(func(tx *gorm.DB) error {
		if tx.Dialector.Name() == "postgres" {
			if err := tx.Clauses(onConflict).CreateInBatches(pricing, pricingUpsertBatchSize).Error; err != nil {
				return s.parseGormError(err)
			}
			return nil
		}
		for i := range pricing {
			if err := tx.Clauses(onConflict).Create(&pricing[i]).Error; err != nil {
				return s.parseGormError(err)
			}
		}
		return nil
	})
}

// UpsertModelPricingAttributes writes only the additional_attributes column
// for the pricing row keyed by (model, provider). The row must already exist
// — callers may not seed pricing rows through this path; the management API
// enforces that. A nil/empty attrs map clears the column to an empty JSON object.
func (s *RDBConfigStore) UpsertModelPricingAttributes(ctx context.Context, model, provider string, attrs map[string]string, tx ...*gorm.DB) (int64, error) {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	var value string
	if len(attrs) == 0 {
		value = "{}"
	} else {
		encoded, err := json.Marshal(attrs)
		if err != nil {
			return 0, fmt.Errorf("marshal additional_attributes: %w", err)
		}
		value = string(encoded)
	}

	res := db.Model(&tables.TableModelPricing{}).
		Where("model = ? AND provider = ?", model, provider).
		Update("additional_attributes", value)
	if res.Error != nil {
		return 0, s.parseGormError(res.Error)
	}
	return res.RowsAffected, nil
}

// DeleteModelPrices deletes all model pricing records from the database.
func (s *RDBConfigStore) DeleteModelPrices(ctx context.Context, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	return txDB.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.TableModelPricing{}).Error
}

func (s *RDBConfigStore) GetPricingOverrides(ctx context.Context, filters PricingOverrideFilters) ([]tables.TablePricingOverride, error) {
	var overrides []tables.TablePricingOverride
	q := s.DB().WithContext(ctx).Model(&tables.TablePricingOverride{})
	if filters.ScopeKind != nil {
		q = q.Where("scope_kind = ?", *filters.ScopeKind)
	}
	if filters.UserID != nil {
		q = q.Where("user_id = ?", *filters.UserID)
	}
	if filters.VirtualKeyID != nil {
		q = q.Where("virtual_key_id = ?", *filters.VirtualKeyID)
	}
	if filters.ProviderID != nil {
		q = q.Where("provider_id = ?", *filters.ProviderID)
	}
	if filters.ProviderKeyID != nil {
		q = q.Where("provider_key_id = ?", *filters.ProviderKeyID)
	}
	if err := q.Order("created_at ASC").Find(&overrides).Error; err != nil {
		return nil, s.parseGormError(err)
	}
	return overrides, nil
}

func (s *RDBConfigStore) GetPricingOverridesPaginated(ctx context.Context, params PricingOverridesQueryParams) ([]tables.TablePricingOverride, int64, error) {
	baseQuery := s.DB().WithContext(ctx).Model(&tables.TablePricingOverride{})

	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(name) LIKE ?", search)
	}
	if params.ScopeKind != nil {
		baseQuery = baseQuery.Where("scope_kind = ?", *params.ScopeKind)
	}
	if params.UserID != nil {
		baseQuery = baseQuery.Where("user_id = ?", *params.UserID)
	}
	if params.VirtualKeyID != nil {
		baseQuery = baseQuery.Where("virtual_key_id = ?", *params.VirtualKeyID)
	}
	if params.ProviderID != nil {
		baseQuery = baseQuery.Where("provider_id = ?", *params.ProviderID)
	}
	if params.ProviderKeyID != nil {
		baseQuery = baseQuery.Where("provider_key_id = ?", *params.ProviderKeyID)
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset

	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}

	if offset < 0 {
		offset = 0
	}

	var overrides []tables.TablePricingOverride
	if err := baseQuery.
		Order("created_at ASC").
		Offset(offset).
		Limit(limit).
		Find(&overrides).Error; err != nil {
		return nil, 0, s.parseGormError(err)
	}
	return overrides, totalCount, nil
}

func (s *RDBConfigStore) GetPricingOverrideByID(ctx context.Context, id string) (*tables.TablePricingOverride, error) {
	var override tables.TablePricingOverride
	if err := s.DB().WithContext(ctx).First(&override, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, s.parseGormError(err)
	}
	return &override, nil
}

func (s *RDBConfigStore) CreatePricingOverride(ctx context.Context, override *tables.TablePricingOverride, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(override).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

func (s *RDBConfigStore) UpdatePricingOverride(ctx context.Context, override *tables.TablePricingOverride, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// created_at is immutable: Save writes every column, so a caller passing a row it
	// didn't read from the DB (e.g. a config.json reload) would otherwise zero it out.
	// A missing row is not an error here — this also serves create-or-update callers,
	// so fall through to Save and let it insert.
	if override.ID != "" {
		var existing tables.TablePricingOverride
		if err := txDB.WithContext(ctx).Select("created_at").First(&existing, "id = ?", override.ID).Error; err == nil {
			override.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if err := txDB.WithContext(ctx).Save(override).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

func (s *RDBConfigStore) DeletePricingOverride(ctx context.Context, id string, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	res := txDB.WithContext(ctx).Delete(&tables.TablePricingOverride{}, "id = ?", id)
	if res.Error != nil {
		return s.parseGormError(res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DATASHEET OVERRIDES METHODS

// GetDatasheetOverrides returns every datasheet override, oldest first so
// application order is stable across nodes.
func (s *RDBConfigStore) GetDatasheetOverrides(ctx context.Context) ([]tables.TableDatasheetOverride, error) {
	var rows []tables.TableDatasheetOverride
	if err := s.DB().WithContext(ctx).Order("created_at ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// GetDatasheetOverrideByID returns one datasheet override or ErrNotFound.
func (s *RDBConfigStore) GetDatasheetOverrideByID(ctx context.Context, id string) (*tables.TableDatasheetOverride, error) {
	var row tables.TableDatasheetOverride
	if err := s.DB().WithContext(ctx).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &row, nil
}

// UpsertDatasheetOverride writes the override for its (provider, model, mode)
// target. An existing row for the same target keeps its ID and created_at, so
// a client saving by target never forks a second row. The write is a single
// ON CONFLICT statement on the target index, so nodes saving the same new
// target at once converge on one row instead of one hitting the index; the
// stored ID and created_at are then read back into override. Without a
// caller-supplied tx both statements run in one transaction, so an error from
// the readback (a cancelled ctx, say) never leaves the write committed.
func (s *RDBConfigStore) UpsertDatasheetOverride(ctx context.Context, override *tables.TableDatasheetOverride, tx ...*gorm.DB) error {
	if len(tx) > 0 {
		return s.upsertDatasheetOverride(tx[0].WithContext(ctx), override)
	}
	return s.DB().WithContext(ctx).Transaction(func(db *gorm.DB) error {
		return s.upsertDatasheetOverride(db, override)
	})
}

// upsertDatasheetOverride runs the target upsert and ID readback on db.
func (s *RDBConfigStore) upsertDatasheetOverride(db *gorm.DB, override *tables.TableDatasheetOverride) error {
	now := time.Now()
	if override.CreatedAt.IsZero() {
		override.CreatedAt = now
	}
	override.UpdatedAt = now
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "provider"}, {Name: "model"}, {Name: "mode"}},
		DoUpdates: clause.AssignmentColumns([]string{"is_custom", "pricing_patch_json", "params_patch_json", "baseline_json", "config_hash", "pricing_claim", "updated_at"}),
	}).Create(override).Error; err != nil {
		if isPricingClaimViolation(err) {
			return ErrDatasheetPricingClaimTaken
		}
		return s.parseGormError(err)
	}
	var stored tables.TableDatasheetOverride
	if err := db.Select("id", "created_at").
		Where("provider = ? AND model = ? AND mode = ?", override.Provider, override.Model, override.Mode).
		First(&stored).Error; err != nil {
		return s.parseGormError(err)
	}
	override.ID = stored.ID
	override.CreatedAt = stored.CreatedAt
	return nil
}

// isPricingClaimViolation reports whether err is the unique index on
// pricing_claim rejecting a second override for the same folded pricing row
// (SQLite names the column, Postgres the index).
func isPricingClaimViolation(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "governance_datasheet_overrides.pricing_claim") || strings.Contains(msg, "idx_datasheet_override_pricing_claim")
}

// DeleteDatasheetOverride removes a datasheet override by ID.
func (s *RDBConfigStore) DeleteDatasheetOverride(ctx context.Context, id string, tx ...*gorm.DB) error {
	txDB := s.DB()
	if len(tx) > 0 {
		txDB = tx[0]
	}
	res := txDB.WithContext(ctx).Delete(&tables.TableDatasheetOverride{}, "id = ?", id)
	if res.Error != nil {
		return s.parseGormError(res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// MODEL PARAMETERS METHODS

// GetModelParameters returns all stored model parameter rows.
func (s *RDBConfigStore) GetModelParameters(ctx context.Context) ([]tables.TableModelParameters, error) {
	var rows []tables.TableModelParameters
	if err := s.DB().WithContext(ctx).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// GetModelParametersByModel retrieves model parameters for a specific model.
func (s *RDBConfigStore) GetModelParametersByModel(ctx context.Context, model string) (*tables.TableModelParameters, error) {
	var params tables.TableModelParameters
	if err := s.DB().WithContext(ctx).Where("model = ?", model).First(&params).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &params, nil
}

// UpsertModelParameters inserts or updates model parameters for a specific model.
// Uses a single atomic ON CONFLICT statement to avoid deadlocks in multinode deployments
// where multiple nodes may attempt concurrent upserts for the same model on startup.
func (s *RDBConfigStore) UpsertModelParameters(ctx context.Context, params *tables.TableModelParameters, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		UpdateAll: true,
	}).Create(params).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

const modelParametersUpsertBatchSize = 100

// UpsertModelParametersBatch inserts or updates model parameters in batches.
// The sync path uses this to avoid one DB round-trip per model parameter row.
func (s *RDBConfigStore) UpsertModelParametersBatch(ctx context.Context, params []tables.TableModelParameters, tx ...*gorm.DB) error {
	if len(params) == 0 {
		return nil
	}
	deduped := make([]tables.TableModelParameters, 0, len(params))
	seen := make(map[string]int, len(params))
	for _, param := range params {
		if idx, ok := seen[param.Model]; ok {
			deduped[idx] = param
			continue
		}
		seen[param.Model] = len(deduped)
		deduped = append(deduped, param)
	}
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	db := txDB.WithContext(ctx)

	onConflict := clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		UpdateAll: true,
	}
	upsert := func(tx *gorm.DB) error {
		// Unlike TableModelPricing, TableModelParameters has no nullable default
		// columns, so GORM's multi-row INSERT does not emit DEFAULT values that
		// SQLite rejects.
		if err := tx.Clauses(onConflict).CreateInBatches(deduped, modelParametersUpsertBatchSize).Error; err != nil {
			return s.parseGormError(err)
		}
		return nil
	}
	if len(tx) > 0 {
		return upsert(db)
	}
	return db.Transaction(upsert)
}

// PLUGINS METHODS

func (s *RDBConfigStore) GetPlugins(ctx context.Context) ([]*tables.TablePlugin, error) {
	var plugins []*tables.TablePlugin
	if err := s.DB().WithContext(ctx).Find(&plugins).Error; err != nil {
		return nil, err
	}
	return plugins, nil
}

func (s *RDBConfigStore) GetPlugin(ctx context.Context, name string) (*tables.TablePlugin, error) {
	var plugin tables.TablePlugin
	if err := s.DB().WithContext(ctx).First(&plugin, "name = ?", name).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &plugin, nil
}

// CreatePlugin creates a new plugin in the database.
func (s *RDBConfigStore) CreatePlugin(ctx context.Context, plugin *tables.TablePlugin, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// Mark plugin as custom if path is not empty
	if plugin.Path != nil && strings.TrimSpace(*plugin.Path) != "" {
		plugin.IsCustom = true
	} else {
		plugin.IsCustom = false
	}
	if err := txDB.WithContext(ctx).Create(plugin).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpsertPlugin creates a new plugin in the database if it doesn't exist, otherwise updates it.
func (s *RDBConfigStore) UpsertPlugin(ctx context.Context, plugin *tables.TablePlugin, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// Mark plugin as custom if path is not empty
	if plugin.Path != nil && strings.TrimSpace(*plugin.Path) != "" {
		plugin.IsCustom = true
	} else {
		plugin.IsCustom = false
	}
	// Upsert plugin (create or update if exists based on unique name)
	if err := txDB.WithContext(ctx).Clauses(
		clause.OnConflict{
			Columns:   []clause.Column{{Name: "name"}},
			UpdateAll: true,
		},
	).Create(plugin).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdatePlugin updates an existing plugin in the database.
func (s *RDBConfigStore) UpdatePlugin(ctx context.Context, plugin *tables.TablePlugin, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	var localTx bool

	if len(tx) > 0 {
		txDB = tx[0]
		localTx = false
	} else {
		txDB = s.DB().Begin()
		localTx = true
	}
	// Mark plugin as custom if path is not empty
	if plugin.Path != nil && strings.TrimSpace(*plugin.Path) != "" {
		plugin.IsCustom = true
	} else {
		plugin.IsCustom = false
	}
	// Lock the row before reading it: everything preserved below is a read-modify-write
	// feeding a delete-and-recreate, so two concurrent edits would otherwise both read the
	// pre-state and the second would drop the first's fields, or race on the unique name.
	var existing tables.TablePlugin
	if err := dbForUpdate(txDB.WithContext(ctx)).Where("name = ?", plugin.Name).First(&existing).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			if localTx {
				txDB.Rollback()
			}
			return err
		}
		// not found — nothing to delete
	} else {
		// Preserve the config.json hash and version across this delete-and-recreate: callers
		// that do not set them (UI/API edits) would otherwise clear them, making the next
		// startup read the file as changed and revert the edit.
		if plugin.ConfigHash == "" {
			plugin.ConfigHash = existing.ConfigHash
		}
		// Placement and order are DB-only - the UI has no control over them and config.json
		// is documented as ignoring them - so a caller that sends neither is not asking to
		// clear them.
		if plugin.Placement == nil {
			plugin.Placement = existing.Placement
		}
		if plugin.Order == nil {
			plugin.Order = existing.Order
		}
		if plugin.Version == 0 {
			plugin.Version = existing.Version
		}
		plugin.CreatedAt = existing.CreatedAt
		if err := txDB.WithContext(ctx).Delete(&existing).Error; err != nil {
			if localTx {
				txDB.Rollback()
			}
			return err
		}
	}
	if err := txDB.WithContext(ctx).Create(plugin).Error; err != nil {
		if localTx {
			txDB.Rollback()
		}
		return s.parseGormError(err)
	}
	if localTx {
		return txDB.Commit().Error
	}
	return nil
}

// DeletePlugin deletes a plugin from the database.
func (s *RDBConfigStore) DeletePlugin(ctx context.Context, name string, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var plugin tables.TablePlugin
	if err := txDB.WithContext(ctx).Where("name = ?", name).First(&plugin).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	return txDB.WithContext(ctx).Delete(&plugin).Error
}

// GOVERNANCE METHODS

// GetRedactedVirtualKeys retrieves redacted virtual keys from the database. Reads
// go through ScopedDB, so a QueryScope on ctx limits the result exactly as it
// does for GetVirtualKey; callers that resolve VK names through this method must
// not see keys outside the caller's scope.
func (s *RDBConfigStore) GetRedactedVirtualKeys(ctx context.Context, ids []string) ([]tables.TableVirtualKey, error) {
	var virtualKeys []tables.TableVirtualKey

	if len(ids) > 0 {
		// One bound parameter for the whole list: ids can hold every VK assigned
		// to an MCP client, which exceeds the bind-parameter limit at scale.
		db := s.ScopedDB(ctx)
		err := db.Select("id, name, description, is_active").Where(queryscope.InStrings(db, "governance_virtual_keys.id", ids)).Find(&virtualKeys).Error
		if err != nil {
			return nil, err
		}
	} else {
		err := s.ScopedDB(ctx).Select("id, name, description, is_active").Find(&virtualKeys).Error
		if err != nil {
			return nil, err
		}
	}
	return virtualKeys, nil
}

// GetRedactedTeams returns the id and name of each team in ids, honouring any
// QueryScope on ctx. An empty ids returns nothing (never every team).
func (s *RDBConfigStore) GetRedactedTeams(ctx context.Context, ids []string) ([]tables.TableTeam, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var teams []tables.TableTeam
	db := s.ScopedDB(ctx)
	if err := db.Select("id, name").Where(queryscope.InStrings(db, "governance_teams.id", ids)).Find(&teams).Error; err != nil {
		return nil, err
	}
	return teams, nil
}

// GetRedactedCustomers returns the id and name of each customer in ids,
// honouring any QueryScope on ctx. An empty ids returns nothing.
func (s *RDBConfigStore) GetRedactedCustomers(ctx context.Context, ids []string) ([]tables.TableCustomer, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var customers []tables.TableCustomer
	db := s.ScopedDB(ctx)
	if err := db.Select("id, name").Where(queryscope.InStrings(db, "governance_customers.id", ids)).Find(&customers).Error; err != nil {
		return nil, err
	}
	return customers, nil
}

// preloadCustomerRelations preloads the customer relations for a virtual key.
func preloadCustomerRelations(db *gorm.DB, prefix string) *gorm.DB {
	relation := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + name
	}
	return preloadCustomerRelationsWithoutVirtualKeys(db, prefix).
		Preload(relation("VirtualKeys"))
}

// preloadCustomerRelationsWithoutVirtualKeys preloads every customer relation
// except VirtualKeys. The paginated list path uses this and reports
// VirtualKeyCount instead, so a customer with thousands of keys doesn't drag
// them all into a page of 25 rows.
func preloadCustomerRelationsWithoutVirtualKeys(db *gorm.DB, prefix string) *gorm.DB {
	relation := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + name
	}
	return db.
		Preload(relation("Teams")).
		Preload(relation("Teams.Budgets")).
		Preload(relation("Budgets")).
		Preload(relation("RateLimit"))
}

// attachCustomerVirtualKeyCounts populates VirtualKeyCount on each customer
// using a single grouped count, avoiding an N+1 over the customers in a page.
// The customers passed in have already been narrowed by any QueryScope on ctx,
// so counting their keys unscoped exposes nothing the caller can't already see.
func (s *RDBConfigStore) attachCustomerVirtualKeyCounts(ctx context.Context, customers []tables.TableCustomer) error {
	if len(customers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(customers))
	for i := range customers {
		ids = append(ids, customers[i].ID)
	}
	var rows []struct {
		CustomerID string
		Count      int
	}
	if err := s.DB().WithContext(ctx).
		Model(&tables.TableVirtualKey{}).
		Select("customer_id, COUNT(*) AS count").
		Where("customer_id IN ?", ids).
		Group("customer_id").
		Scan(&rows).Error; err != nil {
		return err
	}
	countByCustomer := make(map[string]int, len(rows))
	for _, row := range rows {
		countByCustomer[row.CustomerID] = row.Count
	}
	for i := range customers {
		customers[i].VirtualKeyCount = countByCustomer[customers[i].ID]
	}
	return nil
}

// attachCustomerTeamCounts sets TeamCount on each customer with one grouped COUNT,
// so list responses report the count without loading the teams themselves.
func (s *RDBConfigStore) attachCustomerTeamCounts(ctx context.Context, customers []tables.TableCustomer) error {
	if len(customers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(customers))
	for i := range customers {
		ids = append(ids, customers[i].ID)
	}
	var rows []struct {
		CustomerID string
		Count      int
	}
	if err := s.DB().WithContext(ctx).
		Model(&tables.TableTeam{}).
		Select("customer_id, COUNT(*) AS count").
		Where("customer_id IN ?", ids).
		Group("customer_id").
		Scan(&rows).Error; err != nil {
		return err
	}
	countByCustomer := make(map[string]int, len(rows))
	for _, row := range rows {
		countByCustomer[row.CustomerID] = row.Count
	}
	for i := range customers {
		customers[i].TeamCount = countByCustomer[customers[i].ID]
	}
	return nil
}

// preloadVirtualKeyBaseRelations preloads the base relationships for a virtual key.
func preloadVirtualKeyBaseRelations(db *gorm.DB) *gorm.DB {
	return db.
		Preload("Team").
		Preload("Team.Customer").
		Preload("Customer").
		Preload("Budgets").
		Preload("RateLimit").
		Preload("ProviderConfigs").
		Preload("ProviderConfigs.Budgets").
		Preload("ProviderConfigs.RateLimit").
		Preload("ProviderConfigs.Keys", func(db *gorm.DB) *gorm.DB {
			return db.Select("id, name, key_id, models_json, provider")
		}).
		Preload("MCPConfigs").
		Preload("MCPConfigs.MCPClient").
		Preload("AgentGrants").
		Preload("RelayConfigs")
}

// preloadVirtualKeyDetailRelations preloads the detail relationships for a virtual key.
func preloadVirtualKeyDetailRelations(db *gorm.DB) *gorm.DB {
	return preloadCustomerRelations(preloadVirtualKeyBaseRelations(db), "Customer.")
}

// virtualKeyInternalPageSize is the bounded page size used when loading every
// virtual key with preloaded relationships. Keeping each page small avoids
// PostgreSQL's extended protocol parameter limit during GORM preloads.
const virtualKeyInternalPageSize = 1000

// modelConfigInternalPageSize bounds the page size when loading every model config
// with preloaded relationships, for the same reason as virtualKeyInternalPageSize:
// a single un-paginated Find with preloads generates an IN(...) clause with one
// bind parameter per row and exceeds PostgreSQL's 65535-parameter limit at scale.
const modelConfigInternalPageSize = 1000

// ListExpiredVirtualKeysForDeletion returns the keys the daily cleanup job may delete:
// expires_at has passed and delete_after_expire is true, or unset when the client-wide
// default (includeUnset) says expired keys are deleted. Only the columns the job needs
// are selected; it re-fetches each key before deleting it.
func (s *RDBConfigStore) ListExpiredVirtualKeysForDeletion(ctx context.Context, now time.Time, includeUnset bool) ([]tables.TableVirtualKey, error) {
	var keys []tables.TableVirtualKey
	query := s.DB().WithContext(ctx).
		Select("id", "name", "expires_at", "delete_after_expire").
		Where("expires_at IS NOT NULL AND expires_at <= ?", now.UTC())
	if includeUnset {
		query = query.Where("delete_after_expire = ? OR delete_after_expire IS NULL", true)
	} else {
		query = query.Where("delete_after_expire = ?", true)
	}
	err := query.
		Order("expires_at ASC, id ASC").
		Find(&keys).Error
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// DeleteExpiredVirtualKey deletes the key only if it is still expired and eligible
// under the row lock, returning the deleted row, or nil when it no longer qualifies.
// A key without its own flag is deleted only if includeUnset and the client default
// read inside the transaction both allow it.
func (s *RDBConfigStore) DeleteExpiredVirtualKey(ctx context.Context, id string, now time.Time, includeUnset bool) (*tables.TableVirtualKey, error) {
	var deleted *tables.TableVirtualKey
	err := s.DB().WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		var vk tables.TableVirtualKey
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&vk, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if vk.DeleteAfterExpire == nil && includeUnset {
			// The job scanned with the default on; an admin may have turned it off since.
			var clientCfg tables.TableClientConfig
			err := txDB.WithContext(ctx).Select("delete_expired_virtual_keys").First(&clientCfg).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			includeUnset = err == nil && clientCfg.DeleteExpiredVirtualKeys
		}
		if !vk.IsExpiredAt(now) || !vk.DeletesAfterExpire(includeUnset) {
			return nil
		}
		if err := s.DeleteVirtualKey(ctx, id, txDB); err != nil {
			return err
		}
		deleted = &vk
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// GetVirtualKeys retrieves all virtual keys from the database.
func (s *RDBConfigStore) GetVirtualKeys(ctx context.Context) ([]tables.TableVirtualKey, error) {
	var allVirtualKeys []tables.TableVirtualKey
	var lastCreatedAt time.Time
	var lastID string
	hasCursor := false

	start := time.Now()
	pageCount := 0
	defer func() {
		if s.logger != nil {
			s.logger.Info("[startup-timing] GetVirtualKeys loaded %d keys across %d pages in %v", len(allVirtualKeys), pageCount, time.Since(start))
		}
	}()

	for {
		virtualKeys, err := s.getVirtualKeysPage(ctx, virtualKeyInternalPageSize, lastCreatedAt, lastID, hasCursor)
		if err != nil {
			return nil, err
		}
		pageCount++
		if len(virtualKeys) == 0 {
			return allVirtualKeys, nil
		}

		allVirtualKeys = append(allVirtualKeys, virtualKeys...)
		last := virtualKeys[len(virtualKeys)-1]
		lastCreatedAt = last.CreatedAt
		lastID = last.ID
		hasCursor = true
		if len(virtualKeys) < virtualKeyInternalPageSize {
			return allVirtualKeys, nil
		}
	}
}

// virtualKeyKeysetCondition is the keyset predicate the all-VK loaders page by.
// The row comparison is equivalent to "created_at > ? OR (created_at = ? AND
// id > ?)", but Postgres turns it into one index condition on
// idx_virtual_keys_created_at_id and starts the scan at the cursor; the OR form
// can only be a filter, so every page re-read the index from the beginning.
// SQLite supports row values since 3.15.
const virtualKeyKeysetCondition = "(governance_virtual_keys.created_at, governance_virtual_keys.id) > (?, ?)"

// getVirtualKeysPage retrieves one unfiltered page of virtual keys without a
// COUNT query for internal all-key loading paths.
func (s *RDBConfigStore) getVirtualKeysPage(ctx context.Context, limit int, lastCreatedAt time.Time, lastID string, hasCursor bool) ([]tables.TableVirtualKey, error) {
	var virtualKeys []tables.TableVirtualKey
	query := preloadVirtualKeyBaseRelations(s.ScopedDB(ctx))
	if hasCursor {
		query = query.Where(virtualKeyKeysetCondition, lastCreatedAt, lastID)
	}
	if err := query.
		Order("governance_virtual_keys.created_at ASC, governance_virtual_keys.id ASC").
		Limit(limit).
		Find(&virtualKeys).Error; err != nil {
		return nil, err
	}
	return virtualKeys, nil
}

// getGovernanceConfigVirtualKeys loads every virtual key with the preloads needed
// by GetGovernanceConfig (ProviderConfigs and their Keys). It pages with a
// cursor so each preload's generated IN(...) clause stays within PostgreSQL's
// 65535 bind-parameter limit. A single un-paginated Find with these preloads
// fails once the key count exceeds ~65535 ("extended protocol limited to 65535
// parameters"). Mirrors GetVirtualKeys, which is paginated for the same reason.
func (s *RDBConfigStore) getGovernanceConfigVirtualKeys(ctx context.Context, tx ...*gorm.DB) ([]tables.TableVirtualKey, error) {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	var allVirtualKeys []tables.TableVirtualKey
	var lastCreatedAt time.Time
	var lastID string
	hasCursor := false

	for {
		var page []tables.TableVirtualKey
		query := db.WithContext(ctx).
			Preload("ProviderConfigs").
			Preload("ProviderConfigs.Keys", func(db *gorm.DB) *gorm.DB {
				return db.Select("id, name, key_id, models_json, provider")
			})
		if hasCursor {
			query = query.Where(virtualKeyKeysetCondition, lastCreatedAt, lastID)
		}
		if err := query.
			Order("governance_virtual_keys.created_at ASC, governance_virtual_keys.id ASC").
			Limit(virtualKeyInternalPageSize).
			Find(&page).Error; err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return allVirtualKeys, nil
		}
		allVirtualKeys = append(allVirtualKeys, page...)
		last := page[len(page)-1]
		lastCreatedAt = last.CreatedAt
		lastID = last.ID
		hasCursor = true
		if len(page) < virtualKeyInternalPageSize {
			return allVirtualKeys, nil
		}
	}
}

// VirtualKeySearchTerm normalizes a raw search string into the LIKE pattern the
// virtual key search clauses match against. Exported so downstream stores build
// their extra clauses against exactly the same pattern.
func VirtualKeySearchTerm(search string) string {
	return "%" + strings.ToLower(search) + "%"
}

// VirtualKeySearchConditions builds the OR group that a virtual key search
// narrows on: the key's own name, its team's name, or its customer's name - i.e.
// everything the "Assigned To" column can display in OSS, so anything visible on
// screen is also findable - plus the key's metadata (keys and values, matched as
// a substring of the stored JSON).
//
// It returns the condition rather than applying it so downstream stores can OR in
// clauses of their own (enterprise adds the assigned user, whose link table it
// alone knows about) without restating these three.
//
// Subqueries rather than joins: a join against teams/customers would multiply
// rows. The subqueries go through
// Model() so GORM's soft-delete scope applies and a deleted team cannot
// resurrect its keys into the results.
func VirtualKeySearchConditions(db *gorm.DB, search string) *gorm.DB {
	term := VirtualKeySearchTerm(search)
	teamIDs := db.Model(&tables.TableTeam{}).
		Select("id").
		Where("LOWER(name) LIKE ?", term)
	customerIDs := db.Model(&tables.TableCustomer{}).
		Select("id").
		Where("LOWER(name) LIKE ?", term)
	return db.Where("LOWER(governance_virtual_keys.name) LIKE ?", term).
		Or("governance_virtual_keys.team_id IN (?)", teamIDs).
		Or("governance_virtual_keys.customer_id IN (?)", customerIDs).
		Or(`LOWER(governance_virtual_keys.metadata) LIKE ? ESCAPE '\'`, virtualKeyMetadataSearchTerm(search))
}

// virtualKeyMetadataLikeEscaper escapes LIKE metacharacters for an ESCAPE '\' clause.
var virtualKeyMetadataLikeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// virtualKeyMetadataSearchTerm is the LIKE pattern for searching the stored metadata JSON, used
// with ESCAPE '\'. The column holds encoding/json output, which escapes &, <, > (and " and \)
// inside values, so the raw term would miss a value such as "AT&T": the term is encoded the same
// way first. Those encodings contain backslashes, which PostgreSQL's LIKE treats as its default
// escape character, so the backslashes (and any % or _ the user typed) are escaped explicitly and
// match literally on every dialect.
func virtualKeyMetadataSearchTerm(search string) string {
	term := strings.ToLower(search)
	if encoded, err := json.Marshal(term); err == nil {
		term = strings.TrimSuffix(strings.TrimPrefix(string(encoded), `"`), `"`)
	}
	return "%" + virtualKeyMetadataLikeEscaper.Replace(term) + "%"
}

// applyVirtualKeyMetadataFilters narrows q to keys whose metadata carries every
// key/value pair in filters. A key that fails the metadata key rule matches
// nothing rather than being dropped, so a bad filter can never widen the result.
// The key is spliced into the SQLite JSON path, which is safe only because the
// rule restricts it to [a-zA-Z0-9._-].
func applyVirtualKeyMetadataFilters(q *gorm.DB, dialect string, filters map[string]string) (*gorm.DB, error) {
	if len(filters) == 0 {
		return q, nil
	}
	q = q.Where("governance_virtual_keys.metadata IS NOT NULL")
	for key, value := range filters {
		if !tables.IsValidVirtualKeyMetadataKey(key) {
			return q.Where("1 = 0"), nil
		}
		switch dialect {
		case "postgres":
			// Containment on the JSON document; the fragment is marshalled rather than
			// formatted so the value is escaped exactly as JSON requires.
			fragment, err := json.Marshal(map[string]string{key: value})
			if err != nil {
				return nil, err
			}
			q = q.Where("governance_virtual_keys.metadata::jsonb @> ?::jsonb", string(fragment))
		default:
			// Quote the member name so dots and hyphens stay part of the key.
			q = q.Where("json_extract(governance_virtual_keys.metadata, ?) = ?", `$."`+key+`"`, value)
		}
	}
	return q, nil
}

// GetVirtualKeysPaginated retrieves virtual keys with pagination, filtering, and search support.
func (s *RDBConfigStore) GetVirtualKeysPaginated(ctx context.Context, params VirtualKeyQueryParams) ([]tables.TableVirtualKey, int64, error) {
	// Apply pagination defaults
	limit := params.Limit
	if params.Export {
		// Export mode: allow large fetches, cap at 10000 as a safety net
		if limit <= 0 {
			limit = 10000
		}
		if limit > 10000 {
			limit = 10000
		}
	} else {
		if limit <= 0 {
			limit = 25
		}
		if limit > 100 {
			limit = 100
		}
	}

	offset := params.Offset
	if offset < 0 {
		offset = 0
	}

	// ScopedDB applies any caller-supplied row visibility before
	// per-call filters so the total count and the page result agree
	// on what the caller is allowed to see.
	if limit <= virtualKeyInternalPageSize {
		return s.getVirtualKeysWindow(ctx, s.ScopedDB(ctx), params, limit, offset)
	}

	// A window larger than one chunk is loaded by several statements. Run the count
	// and every chunk in one read-only transaction so they all see the same snapshot:
	// otherwise a key created or deleted between chunks shifts the offsets, repeating
	// or skipping a row, and the total disagrees with the rows returned. Postgres needs
	// REPEATABLE READ for that (READ COMMITTED snapshots per statement); a SQLite read
	// transaction already holds one snapshot, and its drivers reject isolation levels.
	var txOpts []*sql.TxOptions
	if s.DB().Dialector.Name() == "postgres" {
		txOpts = append(txOpts, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	}
	var virtualKeys []tables.TableVirtualKey
	var totalCount int64
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		virtualKeys, totalCount, err = s.getVirtualKeysWindow(ctx, s.ScopedDB(ctx, tx), params, limit, offset)
		return err
	}, txOpts...)
	if err != nil {
		return nil, 0, err
	}
	return virtualKeys, totalCount, nil
}

// getVirtualKeysWindow counts the virtual keys matching params on db and loads the
// window [offset, offset+limit) in chunks of at most virtualKeyInternalPageSize.
func (s *RDBConfigStore) getVirtualKeysWindow(ctx context.Context, db *gorm.DB, params VirtualKeyQueryParams, limit, offset int) ([]tables.TableVirtualKey, int64, error) {
	// Build base query with filters
	baseQuery := db.Model(&tables.TableVirtualKey{})

	// A virtual key is assigned to at most one of customer / team / user, so
	// combining assignment filters ORs them rather than narrowing to nothing.
	// UserID has no meaning in the OSS build (the VK↔user link lives in an
	// enterprise table), so it fails closed instead of silently widening the
	// result set; the enterprise store overrides this method to honour it.
	var assignmentClauses []string
	var assignmentArgs []interface{}
	if params.CustomerID != "" {
		assignmentClauses = append(assignmentClauses, "customer_id = ?")
		assignmentArgs = append(assignmentArgs, params.CustomerID)
	}
	if params.TeamID != "" {
		assignmentClauses = append(assignmentClauses, "team_id = ?")
		assignmentArgs = append(assignmentArgs, params.TeamID)
	}
	if params.BusinessUnitID != "" {
		assignmentClauses = append(assignmentClauses, "business_unit_id = ?")
		assignmentArgs = append(assignmentArgs, params.BusinessUnitID)
	}
	if params.UserID != "" {
		assignmentClauses = append(assignmentClauses, "1 = 0")
	}
	if len(assignmentClauses) > 0 {
		baseQuery = baseQuery.Where("("+strings.Join(assignmentClauses, " OR ")+")", assignmentArgs...)
	}
	if params.Search != "" {
		baseQuery = baseQuery.Where(VirtualKeySearchConditions(s.DB().WithContext(ctx), params.Search))
	}
	baseQuery, err := applyVirtualKeyMetadataFilters(baseQuery, s.DB().Dialector.Name(), params.MetadataFilters)
	if err != nil {
		return nil, 0, err
	}
	if len(params.IDs) > 0 {
		baseQuery = baseQuery.Where(queryscope.InStrings(db, "governance_virtual_keys.id", params.IDs))
	}

	// Get total count before pagination
	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	// Determine sort order
	orderClause := "governance_virtual_keys.created_at ASC, governance_virtual_keys.id ASC"
	if params.SortBy != "" {
		dir := "ASC"
		if strings.EqualFold(params.Order, "desc") {
			dir = "DESC"
		}
		switch params.SortBy {
		case "name":
			orderClause = fmt.Sprintf("governance_virtual_keys.name %s, governance_virtual_keys.id ASC", dir)
		case "created_at":
			orderClause = fmt.Sprintf("governance_virtual_keys.created_at %s, governance_virtual_keys.id ASC", dir)
		case "status":
			orderClause = fmt.Sprintf("governance_virtual_keys.is_active %s, governance_virtual_keys.id ASC", dir)
		}
	}

	// Fetch with preloads and pagination
	query := baseQuery
	if !params.SkipRelations {
		query = preloadVirtualKeyBaseRelations(baseQuery)
	}
	// Load the requested window in chunks of at most virtualKeyInternalPageSize.
	// Each preload (ProviderConfigs.Budgets, ProviderConfigs.Keys, ...) binds one
	// parameter per parent row, so a 10,000-key export page with a handful of
	// provider configs per key would exceed the bind-parameter limit in a single
	// Find. Every order clause ends in the unique id, so consecutive offset chunks
	// concatenate to exactly the rows one Find would have returned.
	var virtualKeys []tables.TableVirtualKey
	for loaded := 0; loaded < limit; {
		chunkSize := min(limit-loaded, virtualKeyInternalPageSize)
		var chunk []tables.TableVirtualKey
		if err := query.Session(&gorm.Session{}).
			Order(orderClause).
			Offset(offset + loaded).
			Limit(chunkSize).
			Find(&chunk).Error; err != nil {
			return nil, 0, err
		}
		virtualKeys = append(virtualKeys, chunk...)
		loaded += len(chunk)
		if len(chunk) < chunkSize {
			break
		}
	}
	return virtualKeys, totalCount, nil
}

// GetVirtualKey retrieves a virtual key from the database.
//
// When ctx carries a QueryScope, the query is narrowed to rows the
// caller is allowed to see. A row that exists but falls outside the
// scope returns ErrNotFound, the same response a genuinely-missing
// row produces, so URL guessing cannot distinguish "hidden" from
// "absent".
func (s *RDBConfigStore) GetVirtualKey(ctx context.Context, id string) (*tables.TableVirtualKey, error) {
	var virtualKey tables.TableVirtualKey
	q := preloadVirtualKeyDetailRelations(s.ScopedDB(ctx))
	if err := q.First(&virtualKey, "governance_virtual_keys.id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &virtualKey, nil
}

// GetVirtualKeysByIDs loads the virtual keys in ids with the same relations
// GetVirtualKey loads, in bounded chunks. An id with no row is simply absent;
// an empty ids returns nothing.
func (s *RDBConfigStore) GetVirtualKeysByIDs(ctx context.Context, ids []string) ([]tables.TableVirtualKey, error) {
	var virtualKeys []tables.TableVirtualKey
	// Each preload binds one parameter per parent row, so the keys load in chunks
	// the same size as the export path's.
	for start := 0; start < len(ids); start += virtualKeyInternalPageSize {
		end := min(start+virtualKeyInternalPageSize, len(ids))
		db := s.ScopedDB(ctx)
		var chunk []tables.TableVirtualKey
		if err := preloadVirtualKeyDetailRelations(db).
			Where(queryscope.InStrings(db, "governance_virtual_keys.id", ids[start:end])).
			Find(&chunk).Error; err != nil {
			return nil, err
		}
		virtualKeys = append(virtualKeys, chunk...)
	}
	return virtualKeys, nil
}

// findVirtualKeyByValue resolves a virtual key from a presented value: the
// current value hash first, then a rotation-grace previous value hash that is
// still inside its window, then the plaintext fallback for rows not yet
// migrated to hashed lookups.
func (s *RDBConfigStore) findVirtualKeyByValue(baseQuery *gorm.DB, value string) (*tables.TableVirtualKey, error) {
	valueHash := encrypt.HashSHA256(value)
	var virtualKey tables.TableVirtualKey
	err := baseQuery.Session(&gorm.Session{}).Where("value_hash = ?", valueHash).First(&virtualKey).Error
	if err == nil {
		return &virtualKey, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	// Rotation grace period: a retired value keeps resolving until its expiry.
	// Querying current hashes first guarantees a live value always beats
	// another key's retired value. The window check stays in Go so the
	// exclusive boundary has a single definition (HasActivePreviousValue)
	// across SQL dialects and the in-memory governance store.
	var graceKey tables.TableVirtualKey
	graceErr := baseQuery.Session(&gorm.Session{}).
		Where("previous_value_hash = ?", valueHash).
		Order("previous_value_expires_at DESC").
		First(&graceKey).Error
	if graceErr == nil {
		if graceKey.HasActivePreviousValue(time.Now().UTC()) {
			return &graceKey, nil
		}
	} else if !errors.Is(graceErr, gorm.ErrRecordNotFound) {
		return nil, graceErr
	}
	if schemas.IsSecretRef(value) {
		return nil, ErrNotFound
	}
	// Fallback: plaintext lookup for rows not yet migrated. Only rows still stored in plaintext
	// qualify; an encrypted row's value column holds ciphertext, which is not the key.
	if err := baseQuery.Session(&gorm.Session{}).Where(plaintextRowPredicate).Where("value = ?", value).First(&virtualKey).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &virtualKey, nil
}

// GetVirtualKeyByValue retrieves a virtual key by its value using hash-based lookup.
func (s *RDBConfigStore) GetVirtualKeyByValue(ctx context.Context, value string) (*tables.TableVirtualKey, error) {
	return s.findVirtualKeyByValue(preloadVirtualKeyBaseRelations(s.DB().WithContext(ctx)), value)
}

// GetVirtualKeyQuotaByValue retrieves budget, rate limit, and provider-level limit data for a virtual key.
// This is a lean query that avoids loading Team, Customer, MCPConfigs, and provider Keys.
func (s *RDBConfigStore) GetVirtualKeyQuotaByValue(ctx context.Context, value string) (*tables.TableVirtualKey, error) {
	baseQuery := s.DB().WithContext(ctx).
		Preload("Budgets").
		Preload("RateLimit").
		Preload("ProviderConfigs").
		Preload("ProviderConfigs.Budgets").
		Preload("ProviderConfigs.RateLimit")
	return s.findVirtualKeyByValue(baseQuery, value)
}

// CreateVirtualKey creates a new virtual key in the database.
func (s *RDBConfigStore) CreateVirtualKey(ctx context.Context, virtualKey *tables.TableVirtualKey, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(virtualKey).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateVirtualKey updates an existing virtual key in the database.
func (s *RDBConfigStore) UpdateVirtualKey(ctx context.Context, virtualKey *tables.TableVirtualKey, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateVirtualKey(ctx, virtualKey, transaction)
		})
	}

	txDB := tx[0]

	// Check if record exists by ID or Name
	var existing tables.TableVirtualKey
	err := dbForUpdate(txDB.WithContext(ctx)).
		Where("id = ? OR name = ?", virtualKey.ID, virtualKey.Name).
		First(&existing).Error

	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return s.parseGormError(err)
	}

	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err := txDB.WithContext(ctx).Create(virtualKey).Error; err != nil {
			return s.parseGormError(err)
		}
	} else {
		virtualKey.ID = existing.ID
		// Rotation grace-period state travels with the row: unless the caller is
		// itself performing a rotation (RotatedAt set), preserve the stored
		// previous-value fields so a plain update cannot wipe an in-flight grace
		// window (the Select below writes zero values).
		if virtualKey.RotatedAt == nil {
			virtualKey.PreviousValue = existing.PreviousValue
			virtualKey.PreviousValueHash = existing.PreviousValueHash
			virtualKey.PreviousValueExpiresAt = existing.PreviousValueExpiresAt
			virtualKey.RotatedAt = existing.RotatedAt
		}
		// Preserve NULL when a VK-scoped MC already owns the rate limit; prevents config sync from reverting migration.
		if existing.RateLimitID == nil && virtualKey.RateLimitID != nil {
			var mcCount int64
			if err := txDB.WithContext(ctx).Model(&tables.TableModelConfig{}).
				Where("scope = 'virtual_key' AND scope_id = ? AND model_name = '*' AND provider IS NULL AND rate_limit_id IS NOT NULL", virtualKey.ID).
				Count(&mcCount).Error; err != nil {
				return s.parseGormError(err)
			}
			if mcCount > 0 {
				virtualKey.RateLimitID = nil
			}
		}
		columns := []string{"name", "description", "value", "is_active", "expires_at", "delete_after_expire", "team_id", "customer_id", "business_unit_id", "rate_limit_id", "calendar_aligned", "allow_all_providers", "disable_content_logging", "config_hash", "updated_at", "encryption_status", "value_hash", "previous_value", "previous_value_hash", "previous_value_expires_at", "rotated_at"}
		// Nil metadata means the caller did not set it (a config.json entry without a metadata
		// field, or an update of other fields), so the stored metadata is kept. An empty map is an
		// explicit clear and is written (as NULL, see BeforeSave). Decided here, before BeforeSave
		// collapses the empty map to nil.
		if virtualKey.Metadata != nil {
			columns = append(columns, "metadata")
		}
		if err := txDB.WithContext(ctx).
			Select(columns).
			Updates(virtualKey).Error; err != nil {
			return s.parseGormError(err)
		}
	}
	return nil
}

// GetKeysByIDs retrieves multiple keys by their IDs
func (s *RDBConfigStore) GetKeysByIDs(ctx context.Context, ids []string) ([]tables.TableKey, error) {
	if len(ids) == 0 {
		return []tables.TableKey{}, nil
	}
	var keys []tables.TableKey
	if err := s.DB().WithContext(ctx).Where("key_id IN ?", ids).Find(&keys).Error; err != nil {
		return nil, err
	}
	return keys, nil
}

// GetKeysByProvider retrieves all keys for a specific provider
func (s *RDBConfigStore) GetKeysByProvider(ctx context.Context, provider string) ([]tables.TableKey, error) {
	var keys []tables.TableKey
	if err := s.DB().WithContext(ctx).Where("provider = ?", provider).Find(&keys).Error; err != nil {
		return nil, err
	}
	return keys, nil
}

// GetAllRedactedKeys retrieves all redacted keys from the database.
func (s *RDBConfigStore) GetAllRedactedKeys(ctx context.Context, ids []string) ([]schemas.Key, error) {
	var keys []tables.TableKey
	if len(ids) > 0 {
		err := s.DB().WithContext(ctx).Select("id, key_id, name, models_json, blacklisted_models_json, weight").Where("key_id IN ?", ids).Find(&keys).Error
		if err != nil {
			return nil, err
		}
	} else {
		err := s.DB().WithContext(ctx).Select("id, key_id, name, models_json, blacklisted_models_json, weight").Find(&keys).Error
		if err != nil {
			return nil, err
		}
	}
	redactedKeys := make([]schemas.Key, len(keys))
	for i, key := range keys {
		models := key.Models
		if models == nil {
			models = []string{} // Ensure models is never nil in JSON response
		}
		blacklisted := key.BlacklistedModels
		if blacklisted == nil {
			blacklisted = []string{}
		}
		redactedKeys[i] = schemas.Key{
			ID:                key.KeyID,
			Name:              key.Name,
			Models:            models,
			BlacklistedModels: blacklisted,
			Weight:            getWeight(key.Weight),
		}
	}
	return redactedKeys, nil
}

// DeleteVirtualKey deletes a virtual key from the database.
func (s *RDBConfigStore) DeleteVirtualKey(ctx context.Context, id string, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var revokedGrants int64
	if err := txDB.WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		var virtualKey tables.TableVirtualKey
		if err := dbForUpdate(txDB.WithContext(ctx)).Preload("ProviderConfigs").First(&virtualKey, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		// Delete provider config resources before deleting the configs themselves
		var providerConfigRateLimitIDs []string
		sort.Slice(virtualKey.ProviderConfigs, func(i, j int) bool {
			return virtualKey.ProviderConfigs[i].ID < virtualKey.ProviderConfigs[j].ID
		})
		for _, pc := range virtualKey.ProviderConfigs {
			// Delete the keys join table entries
			if err := txDB.WithContext(ctx).Exec("DELETE FROM governance_virtual_key_provider_config_keys WHERE table_virtual_key_provider_config_id = ?", pc.ID).Error; err != nil {
				return err
			}
			// Delete budgets owned by this provider config
			if err := txDB.WithContext(ctx).Where("provider_config_id = ?", pc.ID).Delete(&tables.TableBudget{}).Error; err != nil {
				return err
			}
			if pc.RateLimitID != nil {
				providerConfigRateLimitIDs = append(providerConfigRateLimitIDs, *pc.RateLimitID)
			}
		}

		// Delete all provider configs associated with the virtual key
		if err := txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyProviderConfig{}, "virtual_key_id = ?", id).Error; err != nil {
			return err
		}
		sort.Strings(providerConfigRateLimitIDs)
		for _, rateLimitID := range providerConfigRateLimitIDs {
			if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", rateLimitID).Error; err != nil {
				return err
			}
		}
		// Delete all MCP configs associated with the virtual key
		if err := txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyMCPConfig{}, "virtual_key_id = ?", id).Error; err != nil {
			return err
		}
		// Delete all direct Agent Gateway grants associated with the virtual key.
		if err := txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyAgentGrant{}, "virtual_key_id = ?", id).Error; err != nil {
			return err
		}
		// Delete the key's relay grants the same way; a grant must not outlive its key.
		if err := txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyRelayGrant{}, "virtual_key_id = ?", id).Error; err != nil {
			return err
		}
		// Warp's own virtual key setting must not outlive the key either: left behind, every Warp turn
		// from a caller with no identity was refused until an administrator chose another key. Cleared,
		// such a caller gets the ordinary "no credential" refusal, which names the setting. Guarded by
		// HasTable for a store that never created Warp's table.
		if txDB.Migrator().HasTable(&tables.TableWarpConfig{}) {
			if err := txDB.WithContext(ctx).Model(&tables.TableWarpConfig{}).Where("virtual_key_id = ?", id).Update("virtual_key_id", "").Error; err != nil {
				return err
			}
		}
		// Delete upstream OAuth flow rows tied to this VK. No flow_mode
		// filter needed: an admin-mode flow row never populates
		// virtual_key_id (see InitiateOAuthFlow), so this can't match one by
		// construction — same reasoning as the auth_mode note below.
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", id).Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
			return err
		}
		// Delete upstream OAuth user tokens tied to this VK. Reads/writes
		// mcp_oauth_tokens (not oauth_user_tokens — that table no longer
		// takes writes); auth_mode is redundant here since a shared row can never
		// carry a virtual_key_id, but scoping explicitly matches the
		// defense-in-depth convention used elsewhere in this file.
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ? AND auth_mode IN ?", id, perUserOauthAuthModes).Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
			return err
		}
		// Revoke gateway-issued OAuth2 grants bound to this VK (vk-mode tokens are
		// keyed by vk_id in bf_sub). They are revoked rather than deleted so they
		// stop minting access tokens on refresh and drop off the active-grants
		// view, while remaining available for reuse detection until the sweep.
		now := time.Now()
		revoked := txDB.WithContext(ctx).Model(&tables.TableOAuth2RefreshToken{}).
			Where("bf_mode = ? AND bf_sub = ? AND revoked_at IS NULL", string(schemas.MCPAuthModeVK), id).
			Update("revoked_at", &now)
		if revoked.Error != nil {
			return revoked.Error
		}
		revokedGrants = revoked.RowsAffected
		// Delete per-user MCP header credentials tied to this VK
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", id).Delete(&tables.TableMCPPerUserHeaderCredential{}).Error; err != nil {
			return err
		}
		// Delete per-user MCP header submission flows tied to this VK
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", id).Delete(&tables.TableMCPPerUserHeaderFlow{}).Error; err != nil {
			return err
		}
		// Delete per-user MCP discoveries made with this VK's credential
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", id).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
			return err
		}
		// Delete budgets owned by this virtual key
		if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", id).Delete(&tables.TableBudget{}).Error; err != nil {
			return err
		}
		// Delete model configs scoped to this virtual key, along with their owned
		// budgets/rate-limits. scope_id has no FK constraint, so this cleanup must be
		// explicit; otherwise per-VK model limits would orphan and leak budget/rate-limit rows.
		if err := s.DeleteModelConfigsForScope(ctx, txDB, tables.ModelConfigScopeVirtualKey, id); err != nil {
			return err
		}
		rateLimitID := virtualKey.RateLimitID
		// Delete the virtual key (use hydrated struct so AfterDelete vault cleanup fires correctly)
		if err := txDB.WithContext(ctx).Delete(&virtualKey).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		// Delete the rate limit associated with the virtual key
		if rateLimitID != nil {
			if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Logged only once committed: inside a caller's transaction the revocation can still roll back.
	if len(tx) == 0 && revokedGrants > 0 && s.logger != nil {
		s.logger.Debug("[oauth2-token] event=family.revoked reason=virtual_key_deleted virtual_key_id=%s revoked_rows=%d", id, revokedGrants)
	}
	return nil
}

// GetVirtualKeyProviderConfigs retrieves all virtual key provider configs from the database, through tx
// when one is given.
func (s *RDBConfigStore) GetVirtualKeyProviderConfigs(ctx context.Context, virtualKeyID string, tx ...*gorm.DB) ([]tables.TableVirtualKeyProviderConfig, error) {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	var virtualKey tables.TableVirtualKey
	if err := db.WithContext(ctx).First(&virtualKey, "id = ?", virtualKeyID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return []tables.TableVirtualKeyProviderConfig{}, nil
		}
		return nil, err
	}
	if virtualKey.ID == "" {
		return nil, nil
	}
	var providerConfigs []tables.TableVirtualKeyProviderConfig
	if err := db.WithContext(ctx).Where("virtual_key_id = ?", virtualKey.ID).Find(&providerConfigs).Error; err != nil {
		return nil, err
	}
	return providerConfigs, nil
}

// CreateVirtualKeyProviderConfig creates a new virtual key provider config in the database.
func (s *RDBConfigStore) CreateVirtualKeyProviderConfig(ctx context.Context, virtualKeyProviderConfig *tables.TableVirtualKeyProviderConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// Store keys before create
	keysToAssociate := virtualKeyProviderConfig.Keys

	// Resolve keys by name/key_id if they don't have database IDs
	// This handles config file inputs that only specify name
	if len(keysToAssociate) > 0 {
		resolvedKeys := make([]tables.TableKey, 0, len(keysToAssociate))
		var unresolvedKeys []string
		for i, k := range keysToAssociate {
			// If key already has a database ID (from UI), use it directly
			if k.ID > 0 {
				resolvedKeys = append(resolvedKeys, k)
				continue
			}
			// Otherwise resolve by KeyID or Name (from config file)
			var dbKey tables.TableKey
			var resolved bool
			if k.KeyID != "" {
				if err := txDB.WithContext(ctx).Where("key_id = ?", k.KeyID).First(&dbKey).Error; err == nil {
					resolvedKeys = append(resolvedKeys, dbKey)
					resolved = true
				}
			}
			if !resolved && k.Name != "" {
				if err := txDB.WithContext(ctx).Where("name = ? AND provider = ?", k.Name, virtualKeyProviderConfig.Provider).First(&dbKey).Error; err == nil {
					resolvedKeys = append(resolvedKeys, dbKey)
					resolved = true
				}
			}
			if !resolved {
				// Collect identifier for unresolved key
				if k.KeyID != "" {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("key_id=%s", k.KeyID))
				} else if k.Name != "" {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("name=%s", k.Name))
				} else {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("key[%d]", i))
				}
			}
		}
		if len(unresolvedKeys) > 0 {
			return &ErrUnresolvedKeys{Identifiers: unresolvedKeys}
		}
		keysToAssociate = resolvedKeys
	}
	sortTableKeysByID(keysToAssociate)

	// Clear Keys before Create to prevent GORM from auto-associating unresolved keys (with ID=0)
	// We'll manually associate the resolved keys after Create
	virtualKeyProviderConfig.Keys = nil

	if err := txDB.WithContext(ctx).Create(virtualKeyProviderConfig).Error; err != nil {
		return s.parseGormError(err)
	}

	// Associate keys after the provider config has an ID
	if len(keysToAssociate) > 0 {
		if err := txDB.WithContext(ctx).Model(virtualKeyProviderConfig).Association("Keys").Append(keysToAssociate); err != nil {
			return err
		}
	}
	return nil
}

// Bounds for the set-based provider-config replacement below. They exist to keep
// a single statement's payload predictable no matter how many providers a caller
// supplies: without them, a virtual key with thousands of providers would build
// one enormous multi-row INSERT or one enormous IN (...) list.
const (
	// Max rows per INSERT statement.
	virtualKeyProviderConfigInsertBatchSize = 100
	// Max values per IN (...) predicate.
	virtualKeyProviderConfigIDChunkSize = 1000
)

// providerKeyName identifies a key by the pair that is actually unique for it.
// Key names are only unique within a provider, so a bare name is not a safe map
// key when several providers are being resolved in one pass.
type providerKeyName struct {
	provider string
	name     string
}

// unresolvedKeyIdentifier renders a key reference for an error message, using
// whichever identifier the caller actually supplied. index is the key's position
// within its provider config and is only used when the reference is entirely
// blank, so the error can still point at something.
func unresolvedKeyIdentifier(key tables.TableKey, index int) string {
	switch {
	case key.KeyID != "":
		return fmt.Sprintf("key_id=%s", key.KeyID)
	case key.Name != "":
		return fmt.Sprintf("name=%s", key.Name)
	default:
		return fmt.Sprintf("key[%d]", index)
	}
}

// ReplaceVirtualKeyProviderConfigs atomically swaps a virtual key's entire provider
// config set — deleting the old rows and inserting the new ones — inside the caller's
// transaction.
//
// Why this exists: the previous call site looped over old configs calling
// DeleteVirtualKeyProviderConfig, then looped over new ones calling
// CreateVirtualKeyProviderConfig. That is ~4 statements per provider per virtual key,
// which dominated wall-clock time for callers that rewrite provider configs across
// thousands of virtual keys in one operation.
// This does the same work as a handful of set-based statements instead.
//
// Delete parity with DeleteVirtualKeyProviderConfig is deliberate and must be preserved:
// it removes the config-key join rows, the budgets owned by the config, the config row
// itself, and the config's rate limit. Anything added there must be added here too.
//
// Callers should note it mutates providerConfigs in place: IDs are zeroed before insert,
// then populated by the database, and Keys is detached so GORM does not auto-upsert the
// association (the join rows are written explicitly below).
//
// Requires an existing transaction so a partial replacement can never be committed.
func (s *RDBConfigStore) ReplaceVirtualKeyProviderConfigs(ctx context.Context, virtualKeyID string, providerConfigs []tables.TableVirtualKeyProviderConfig, txDB *gorm.DB) error {
	if txDB == nil {
		return fmt.Errorf("ReplaceVirtualKeyProviderConfigs requires a transaction, got nil tx")
	}
	txDB = txDB.WithContext(ctx)

	// Phase 1: read the outgoing rows. Locked FOR UPDATE so a concurrent writer
	// cannot delete or repoint them between this read and the deletes below.
	var oldConfigs []tables.TableVirtualKeyProviderConfig
	if err := dbForUpdate(txDB).Where("virtual_key_id = ?", virtualKeyID).Order("id").Find(&oldConfigs).Error; err != nil {
		return err
	}
	oldIDs := make([]uint, 0, len(oldConfigs))
	oldRateLimitIDs := make([]string, 0, len(oldConfigs))
	for i := range oldConfigs {
		oldIDs = append(oldIDs, oldConfigs[i].ID)
		if oldConfigs[i].RateLimitID != nil {
			oldRateLimitIDs = append(oldRateLimitIDs, *oldConfigs[i].RateLimitID)
		}
	}
	// Phase 2: delete children before parents. Join rows and budgets reference the
	// config row, so they must go first or the FKs would block the delete.
	for start := 0; start < len(oldIDs); start += virtualKeyProviderConfigIDChunkSize {
		end := min(start+virtualKeyProviderConfigIDChunkSize, len(oldIDs))
		ids := oldIDs[start:end]
		if err := txDB.Where("table_virtual_key_provider_config_id IN ?", ids).Delete(&tables.TableVirtualKeyProviderConfigKey{}).Error; err != nil {
			return err
		}
		if err := txDB.Where("provider_config_id IN ?", ids).Delete(&tables.TableBudget{}).Error; err != nil {
			return err
		}
		if err := txDB.Where("id IN ?", ids).Delete(&tables.TableVirtualKeyProviderConfig{}).Error; err != nil {
			return err
		}
	}
	// Rate limits are deleted last: the config row holds the FK to them, so they
	// only become unreferenced once every config chunk above is gone.
	for start := 0; start < len(oldRateLimitIDs); start += virtualKeyProviderConfigIDChunkSize {
		end := min(start+virtualKeyProviderConfigIDChunkSize, len(oldRateLimitIDs))
		if err := txDB.Where("id IN ?", oldRateLimitIDs[start:end]).Delete(&tables.TableRateLimit{}).Error; err != nil {
			return err
		}
	}
	// An empty incoming set means "remove all providers", which the deletes above
	// have already done.
	if len(providerConfigs) == 0 {
		return nil
	}

	// Phase 3: collect the key references that still need resolving. A key carried
	// over with a populated ID is already resolved; the rest are identified either
	// by KeyID (UI input) or by name alone (config-file input). Both forms are
	// gathered here and resolved in batched passes so the whole set costs a
	// handful of queries rather than one per key.
	keyIDs := make([]string, 0)
	namesByProvider := make(map[string][]string)
	for i := range providerConfigs {
		providerConfigs[i].ID = 0
		providerConfigs[i].VirtualKeyID = virtualKeyID
		for j := range providerConfigs[i].Keys {
			key := providerConfigs[i].Keys[j]
			if key.ID > 0 {
				continue
			}
			if key.KeyID != "" {
				keyIDs = append(keyIDs, key.KeyID)
			}
			// A key can carry both, because KeyID lookup is allowed to miss and
			// fall back to the name. Queue the name in that case too.
			if key.Name != "" {
				provider := providerConfigs[i].Provider
				namesByProvider[provider] = append(namesByProvider[provider], key.Name)
			}
		}
	}
	resolvedByKeyID := make(map[string]tables.TableKey, len(keyIDs))
	for start := 0; start < len(keyIDs); start += virtualKeyProviderConfigIDChunkSize {
		end := min(start+virtualKeyProviderConfigIDChunkSize, len(keyIDs))
		var keys []tables.TableKey
		if err := txDB.Where("key_id IN ?", keyIDs[start:end]).Find(&keys).Error; err != nil {
			return err
		}
		for i := range keys {
			resolvedByKeyID[keys[i].KeyID] = keys[i]
		}
	}
	// Names are only unique within a provider, so they are batched per provider
	// and keyed by the pair. The provider count is bounded by the incoming config
	// set, and each provider's names are chunked like every other IN (...) here.
	resolvedByName := make(map[providerKeyName]tables.TableKey)
	for provider, names := range namesByProvider {
		for start := 0; start < len(names); start += virtualKeyProviderConfigIDChunkSize {
			end := min(start+virtualKeyProviderConfigIDChunkSize, len(names))
			var keys []tables.TableKey
			if err := txDB.Where("provider = ? AND name IN ?", provider, names[start:end]).Find(&keys).Error; err != nil {
				return err
			}
			for i := range keys {
				resolvedByName[providerKeyName{provider: provider, name: keys[i].Name}] = keys[i]
			}
		}
	}
	// Phase 4: pair each config with its resolved keys. Collect every unresolved
	// reference before failing so the error names all of them at once, and so an
	// unresolved key aborts the transaction rather than silently dropping a grant.
	var unresolved []string
	keysByConfig := make([][]tables.TableKey, len(providerConfigs))
	for i := range providerConfigs {
		for j := range providerConfigs[i].Keys {
			key := providerConfigs[i].Keys[j]
			if key.ID == 0 {
				// Same precedence as the single-config path: KeyID wins, and a
				// KeyID that fails to resolve falls back to the name rather than
				// failing outright.
				resolvedKey, ok := resolvedByKeyID[key.KeyID]
				if !ok && key.Name != "" {
					resolvedKey, ok = resolvedByName[providerKeyName{provider: providerConfigs[i].Provider, name: key.Name}]
				}
				if !ok {
					unresolved = append(unresolved, unresolvedKeyIdentifier(key, j))
					continue
				}
				key = resolvedKey
			}
			keysByConfig[i] = append(keysByConfig[i], key)
		}
		providerConfigs[i].Keys = nil
	}
	if len(unresolved) > 0 {
		return &ErrUnresolvedKeys{Identifiers: unresolved}
	}

	// Phase 5: insert. Config rows first so the database assigns their IDs, which
	// the join rows below need.
	// CreateInBatches already splits the slice into batchSize-sized INSERTs, so the
	// bound is enforced here without an extra chunking loop. Keys is omitted because
	// the join rows are written explicitly below.
	if err := txDB.Omit("Keys").CreateInBatches(providerConfigs, virtualKeyProviderConfigInsertBatchSize).Error; err != nil {
		return s.parseGormError(err)
	}
	joinRows := make([]tables.TableVirtualKeyProviderConfigKey, 0)
	for i := range providerConfigs {
		for j := range keysByConfig[i] {
			joinRows = append(joinRows, tables.TableVirtualKeyProviderConfigKey{
				TableVirtualKeyProviderConfigID: providerConfigs[i].ID,
				TableKeyID:                      keysByConfig[i][j].ID,
			})
		}
	}
	if len(joinRows) == 0 {
		return nil
	}
	if err := txDB.CreateInBatches(joinRows, virtualKeyProviderConfigInsertBatchSize).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateVirtualKeyProviderConfig updates a virtual key provider config in the database.
func (s *RDBConfigStore) UpdateVirtualKeyProviderConfig(ctx context.Context, virtualKeyProviderConfig *tables.TableVirtualKeyProviderConfig, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateVirtualKeyProviderConfig(ctx, virtualKeyProviderConfig, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]
	if virtualKeyProviderConfig.ID != 0 {
		var existing tables.TableVirtualKeyProviderConfig
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", virtualKeyProviderConfig.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	}

	// Store keys before save
	keysToAssociate := virtualKeyProviderConfig.Keys

	// Resolve keys by name/key_id if they don't have database IDs
	// This handles config file inputs that only specify name
	if len(keysToAssociate) > 0 {
		resolvedKeys := make([]tables.TableKey, 0, len(keysToAssociate))
		var unresolvedKeys []string
		for i, k := range keysToAssociate {
			// If key already has a database ID (from UI), use it directly
			if k.ID > 0 {
				resolvedKeys = append(resolvedKeys, k)
				continue
			}
			// Otherwise resolve by KeyID or Name (from config file)
			var dbKey tables.TableKey
			var resolved bool
			if k.KeyID != "" {
				if err := txDB.WithContext(ctx).Where("key_id = ?", k.KeyID).First(&dbKey).Error; err == nil {
					resolvedKeys = append(resolvedKeys, dbKey)
					resolved = true
				}
			}
			if !resolved && k.Name != "" {
				if err := txDB.WithContext(ctx).Where("name = ? AND provider = ?", k.Name, virtualKeyProviderConfig.Provider).First(&dbKey).Error; err == nil {
					resolvedKeys = append(resolvedKeys, dbKey)
					resolved = true
				}
			}
			if !resolved {
				// Collect identifier for unresolved key
				if k.KeyID != "" {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("key_id=%s", k.KeyID))
				} else if k.Name != "" {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("name=%s", k.Name))
				} else {
					unresolvedKeys = append(unresolvedKeys, fmt.Sprintf("key[%d]", i))
				}
			}
		}
		if len(unresolvedKeys) > 0 {
			return &ErrUnresolvedKeys{Identifiers: unresolvedKeys}
		}
		keysToAssociate = resolvedKeys
	}
	sortTableKeysByID(keysToAssociate)

	// Clear Keys before Save to prevent GORM from auto-associating unresolved keys (with ID=0)
	// We'll manually manage the association after Save
	virtualKeyProviderConfig.Keys = nil

	if err := txDB.WithContext(ctx).Save(virtualKeyProviderConfig).Error; err != nil {
		return s.parseGormError(err)
	}

	// Clear existing key associations and set new ones
	if err := txDB.WithContext(ctx).Model(virtualKeyProviderConfig).Association("Keys").Clear(); err != nil {
		return err
	}
	if len(keysToAssociate) > 0 {
		if err := txDB.WithContext(ctx).Model(virtualKeyProviderConfig).Association("Keys").Append(keysToAssociate); err != nil {
			return err
		}
	}
	return nil
}

// DeleteVirtualKeyProviderConfig deletes a virtual key provider config from the database.
func (s *RDBConfigStore) DeleteVirtualKeyProviderConfig(ctx context.Context, id uint, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteVirtualKeyProviderConfig(ctx, id, transaction)
		})
	}

	var txDB *gorm.DB
	txDB = tx[0]
	// First fetch the provider config to get budget and rate limit IDs
	var providerConfig tables.TableVirtualKeyProviderConfig
	if err := dbForUpdate(txDB.WithContext(ctx)).First(&providerConfig, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := txDB.WithContext(ctx).Exec("DELETE FROM governance_virtual_key_provider_config_keys WHERE table_virtual_key_provider_config_id = ?", id).Error; err != nil {
		return err
	}
	// Store the rate limit ID before deleting
	rateLimitID := providerConfig.RateLimitID
	// Delete budgets owned by this provider config
	if err := txDB.WithContext(ctx).Where("provider_config_id = ?", id).Delete(&tables.TableBudget{}).Error; err != nil {
		return err
	}
	// Delete the provider config
	if err := txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyProviderConfig{}, "id = ?", id).Error; err != nil {
		return err
	}
	// Delete the rate limit if it exists
	if rateLimitID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetVirtualKeyMCPConfigs retrieves all virtual key MCP configs from the database, through tx when one
// is given.
func (s *RDBConfigStore) GetVirtualKeyMCPConfigs(ctx context.Context, virtualKeyID string, tx ...*gorm.DB) ([]tables.TableVirtualKeyMCPConfig, error) {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	var virtualKey tables.TableVirtualKey
	if err := db.WithContext(ctx).First(&virtualKey, "id = ?", virtualKeyID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return []tables.TableVirtualKeyMCPConfig{}, nil
		}
		return nil, err
	}
	if virtualKey.ID == "" {
		return nil, nil
	}
	var mcpConfigs []tables.TableVirtualKeyMCPConfig
	if err := db.WithContext(ctx).Preload("MCPClient").Where("virtual_key_id = ?", virtualKey.ID).Find(&mcpConfigs).Error; err != nil {
		return nil, err
	}
	return mcpConfigs, nil
}

// GetVirtualKeyMCPConfigsByMCPClientID retrieves all VK MCP configs for a given MCP client.
func (s *RDBConfigStore) GetVirtualKeyMCPConfigsByMCPClientID(ctx context.Context, mcpClientID uint) ([]tables.TableVirtualKeyMCPConfig, error) {
	var configs []tables.TableVirtualKeyMCPConfig
	if err := s.DB().WithContext(ctx).Where("mcp_client_id = ?", mcpClientID).Find(&configs).Error; err != nil {
		return nil, err
	}
	return configs, nil
}

// GetVirtualMCPs returns every definition (enabled and disabled); AfterFind decodes each row's
// ParsedTools.
func (s *RDBConfigStore) GetVirtualMCPs(ctx context.Context) ([]tables.TableVirtualMCP, error) {
	var defs []tables.TableVirtualMCP
	if err := s.DB().WithContext(ctx).Find(&defs).Error; err != nil {
		return nil, err
	}
	return defs, nil
}

// GetVirtualMCPAssignments returns each VK's assigned Virtual MCP IDs, keyed by VK row ID.
func (s *RDBConfigStore) GetVirtualMCPAssignments(ctx context.Context) (map[string][]uint, error) {
	var assignments []tables.TableVirtualKeyVirtualMCP
	if err := s.DB().WithContext(ctx).Find(&assignments).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]uint, len(assignments))
	for _, a := range assignments {
		out[a.VirtualKeyID] = append(out[a.VirtualKeyID], a.VirtualMCPID)
	}
	return out, nil
}

// CreateVirtualMCP inserts a Virtual MCP. The endpoint_slug is taken from the caller's slug when set,
// else derived from the name; a slug collision is reported as ErrMCPEndpointSlugExists rather than
// auto-suffixed. Name uniqueness is left to the table's own unique index.
func (s *RDBConfigStore) CreateVirtualMCP(ctx context.Context, def *tables.TableVirtualMCP) error {
	db := s.DB().WithContext(ctx)
	base := def.EndpointSlug
	if base == "" {
		base = def.Name
	}
	def.EndpointSlug = Slugify(base)
	if def.EndpointSlug == "" {
		return ErrMCPEndpointSlugInvalid
	}

	if taken, err := s.MCPEndpointSlugTaken(ctx, def.EndpointSlug); err != nil {
		return err
	} else if taken {
		return ErrMCPEndpointSlugExists
	}

	// Capture intent before Create: enabled has a default:true, which gorm applies to a false and
	// writes back into the struct, so the check must use the pre-insert value.
	wantEnabled := def.Enabled
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(def).Error; err != nil {
			if isUniqueConstraintError(err) {
				if taken, checkErr := s.MCPEndpointSlugTaken(ctx, def.EndpointSlug); checkErr == nil && taken {
					return ErrMCPEndpointSlugExists
				}
			}
			return err
		}
		if !wantEnabled {
			return tx.Model(def).Update("enabled", false).Error
		}
		return nil
	})
}

// MCPEndpointSlugTaken reports whether a Virtual MCP or MCP client already uses the slug, across both
// tables (the /mcp/<slug> namespace is shared). Create-time check: no self-exclusion.
func (s *RDBConfigStore) MCPEndpointSlugTaken(ctx context.Context, slug string) (bool, error) {
	db := s.DB().WithContext(ctx)
	var count int64
	if err := db.Model(&tables.TableVirtualMCP{}).Where("endpoint_slug = ?", slug).Count(&count).Error; err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := db.Model(&tables.TableMCPClient{}).Where("endpoint_slug = ?", slug).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *RDBConfigStore) GetVirtualMCPByID(ctx context.Context, id uint) (*tables.TableVirtualMCP, error) {
	var def tables.TableVirtualMCP
	err := s.ScopedDB(ctx).First(&def, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &def, nil
}

func (s *RDBConfigStore) GetVirtualMCPByName(ctx context.Context, name string) (*tables.TableVirtualMCP, error) {
	var def tables.TableVirtualMCP
	err := s.ScopedDB(ctx).Where("name = ?", name).First(&def).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &def, nil
}

func (s *RDBConfigStore) GetVirtualMCPsPaginated(ctx context.Context, params VirtualMCPsQueryParams) ([]tables.TableVirtualMCP, int64, error) {
	q := s.ScopedDB(ctx).Model(&tables.TableVirtualMCP{})
	if params.Search != "" {
		q = q.Where("LOWER(name) LIKE ?", "%"+strings.ToLower(params.Search)+"%")
	}
	if params.MCPClientID != "" {
		needle := virtualMCPToolsClientNeedle(params.MCPClientID)
		if s.DB().Dialector.Name() == "sqlite" {
			// SQLite's LIKE folds ASCII case, and client_id is unique case-sensitively; instr compares exactly.
			q = q.Where("instr(tools, ?) > 0", needle)
		} else {
			q = q.Where(`tools LIKE ? ESCAPE '\'`, "%"+virtualKeyMetadataLikeEscaper.Replace(needle)+"%")
		}
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var defs []tables.TableVirtualMCP
	// id DESC breaks ties so rows sharing a created_at keep a stable order across offset pages.
	q = q.Order("created_at DESC").Order("id DESC").Offset(params.Offset)
	if params.Limit > 0 {
		q = q.Limit(params.Limit)
	}
	if err := q.Find(&defs).Error; err != nil {
		return nil, 0, err
	}
	return defs, total, nil
}

// virtualMCPToolsClientNeedle is the text that marks a Virtual MCP's tools column as naming clientID
// as a spec's mcp_client_id. The column holds the encoding/json output of BeforeSave, so the needle is
// encoded the same way: the key and the quoted id together match only that exact id, never a prefix of
// a longer id or a tool name that happens to equal it. A LIKE caller must escape its metacharacters,
// and the backslashes encoding/json emits for &, <, >, so they match literally on every dialect.
func virtualMCPToolsClientNeedle(clientID string) string {
	encoded, err := json.Marshal(clientID)
	if err != nil {
		encoded = []byte(`"` + clientID + `"`)
	}
	return `"mcp_client_id":` + string(encoded)
}

// UpdateVirtualMCP persists a Virtual MCP, keeping endpoint_slug and created_at immutable. Name
// uniqueness is enforced by the table's own unique index.
func (s *RDBConfigStore) UpdateVirtualMCP(ctx context.Context, def *tables.TableVirtualMCP) error {
	return s.DB().WithContext(ctx).Omit("endpoint_slug", "created_at").Save(def).Error
}

// DeleteVirtualMCP removes a Virtual MCP and its VK assignments (explicit, so it holds on any DB
// regardless of FK cascade support).
func (s *RDBConfigStore) DeleteVirtualMCP(ctx context.Context, id uint) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("tool_group_id = ?", id).Delete(&tables.TableVirtualKeyVirtualMCP{}).Error; err != nil {
			return err
		}
		return tx.Delete(&tables.TableVirtualMCP{}, id).Error
	})
}

// AttachVirtualMCPToVirtualKey links a Virtual MCP to a VK, idempotently.
func (s *RDBConfigStore) AttachVirtualMCPToVirtualKey(ctx context.Context, vmcpID uint, virtualKeyID string) error {
	assoc := tables.TableVirtualKeyVirtualMCP{VirtualMCPID: vmcpID, VirtualKeyID: virtualKeyID}
	return s.DB().WithContext(ctx).Where(assoc).FirstOrCreate(&assoc).Error
}

func (s *RDBConfigStore) DetachVirtualMCPFromVirtualKey(ctx context.Context, vmcpID uint, virtualKeyID string) error {
	return s.DB().WithContext(ctx).
		Where("tool_group_id = ? AND virtual_key_id = ?", vmcpID, virtualKeyID).
		Delete(&tables.TableVirtualKeyVirtualMCP{}).Error
}

func (s *RDBConfigStore) GetVirtualKeyIDsForVirtualMCP(ctx context.Context, vmcpID uint) ([]string, error) {
	var ids []string
	err := s.DB().WithContext(ctx).Model(&tables.TableVirtualKeyVirtualMCP{}).
		Where("tool_group_id = ?", vmcpID).
		Pluck("virtual_key_id", &ids).Error
	return ids, err
}

func (s *RDBConfigStore) GetVirtualMCPIDsForVirtualKey(ctx context.Context, virtualKeyID string) ([]uint, error) {
	var ids []uint
	err := s.DB().WithContext(ctx).Model(&tables.TableVirtualKeyVirtualMCP{}).
		Where("virtual_key_id = ?", virtualKeyID).
		Pluck("tool_group_id", &ids).Error
	return ids, err
}

// GetVirtualKeyIDsForVirtualMCPs returns assigned virtual-key IDs for a set of Virtual MCPs in one
// query, grouped by Virtual MCP ID.
func (s *RDBConfigStore) GetVirtualKeyIDsForVirtualMCPs(ctx context.Context, vmcpIDs []uint) (map[uint][]string, error) {
	result := make(map[uint][]string, len(vmcpIDs))
	if len(vmcpIDs) == 0 {
		return result, nil
	}
	var rows []tables.TableVirtualKeyVirtualMCP
	if err := s.DB().WithContext(ctx).
		Where("tool_group_id IN ?", vmcpIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.VirtualMCPID] = append(result[row.VirtualMCPID], row.VirtualKeyID)
	}
	return result, nil
}

// GetVirtualKeyMCPConfigsByMCPClientIDs retrieves all VK MCP configs for a set of MCP client IDs in one query.
func (s *RDBConfigStore) GetVirtualKeyMCPConfigsByMCPClientIDs(ctx context.Context, mcpClientIDs []uint) ([]tables.TableVirtualKeyMCPConfig, error) {
	if len(mcpClientIDs) == 0 {
		return nil, nil
	}
	var configs []tables.TableVirtualKeyMCPConfig
	if err := s.DB().WithContext(ctx).Where("mcp_client_id IN ?", mcpClientIDs).Find(&configs).Error; err != nil {
		return nil, err
	}
	return configs, nil
}

// GetVirtualKeyMCPConfigsByMCPClientStringIDs retrieves all VK MCP configs for a set of string client IDs
// (the ClientID varchar column, not the DB primary key) in one query.
func (s *RDBConfigStore) GetVirtualKeyMCPConfigsByMCPClientStringIDs(ctx context.Context, clientIDs []string) ([]tables.TableVirtualKeyMCPConfig, error) {
	if len(clientIDs) == 0 {
		return nil, nil
	}
	var configs []tables.TableVirtualKeyMCPConfig
	err := s.DB().WithContext(ctx).
		Preload("MCPClient").
		Joins("JOIN config_mcp_clients ON config_mcp_clients.id = governance_virtual_key_mcp_configs.mcp_client_id").
		Where("config_mcp_clients.client_id IN ?", clientIDs).
		Find(&configs).Error
	if err != nil {
		return nil, err
	}
	return configs, nil
}

// CreateVirtualKeyMCPConfig creates a new virtual key MCP config in the database.
func (s *RDBConfigStore) CreateVirtualKeyMCPConfig(ctx context.Context, virtualKeyMCPConfig *tables.TableVirtualKeyMCPConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(virtualKeyMCPConfig).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateVirtualKeyMCPConfig updates a virtual key provider config in the database.
func (s *RDBConfigStore) UpdateVirtualKeyMCPConfig(ctx context.Context, virtualKeyMCPConfig *tables.TableVirtualKeyMCPConfig, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateVirtualKeyMCPConfig(ctx, virtualKeyMCPConfig, transaction)
		})
	}

	txDB := tx[0]
	if virtualKeyMCPConfig.ID != 0 {
		var existing tables.TableVirtualKeyMCPConfig
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", virtualKeyMCPConfig.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	}
	if err := txDB.WithContext(ctx).Save(virtualKeyMCPConfig).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// DeleteVirtualKeyMCPConfig deletes a virtual key provider config from the database.
func (s *RDBConfigStore) DeleteVirtualKeyMCPConfig(ctx context.Context, id uint, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteVirtualKeyMCPConfig(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	var existing tables.TableVirtualKeyMCPConfig
	if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	return txDB.WithContext(ctx).Delete(&tables.TableVirtualKeyMCPConfig{}, "id = ?", id).Error
}

const teamSelectWithVKCount = "governance_teams.*, (SELECT COUNT(*) FROM governance_virtual_keys WHERE team_id = governance_teams.id) AS virtual_key_count"

// GetTeams retrieves all teams from the database.
//
// When ctx carries a QueryScope, the query is narrowed to teams the
// caller is allowed to see.
func (s *RDBConfigStore) GetTeams(ctx context.Context, customerID string) ([]tables.TableTeam, error) {
	// Preload relationships for complete information
	query := s.ScopedDB(ctx).
		Select(teamSelectWithVKCount).
		Preload("Customer").Preload("Budgets").Preload("RateLimit")
	// Optional filtering by customer
	if customerID != "" {
		query = query.Where("customer_id = ?", customerID)
	}
	var teams []tables.TableTeam
	if err := query.Order("created_at ASC").Find(&teams).Error; err != nil {
		return nil, err
	}
	return teams, nil
}

// GetTeamsPaginated retrieves teams with pagination, filtering, and search support.
//
// When ctx carries a QueryScope, the query is narrowed to teams the
// caller is allowed to see.
func (s *RDBConfigStore) GetTeamsPaginated(ctx context.Context, params TeamsQueryParams) ([]tables.TableTeam, int64, error) {
	baseQuery := s.ScopedDB(ctx).Model(&tables.TableTeam{})

	if params.CustomerID != "" {
		baseQuery = baseQuery.Where("customer_id = ?", params.CustomerID)
	}
	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(name) LIKE ?", search)
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset
	if limit <= 0 {
		limit = 25
	}
	if offset < 0 {
		offset = 0
	}

	var teams []tables.TableTeam
	if err := baseQuery.
		Select(teamSelectWithVKCount).
		Preload("Customer").Preload("Budgets").Preload("RateLimit").
		Order("created_at ASC, id ASC").
		Offset(offset).Limit(limit).
		Find(&teams).Error; err != nil {
		return nil, 0, err
	}

	return teams, totalCount, nil
}

// GetTeam retrieves a specific team from the database.
//
// When ctx carries a QueryScope, a team that doesn't satisfy the scope
// returns ErrNotFound; the caller cannot distinguish "doesn't exist"
// from "not visible," matching the leak-prevention contract used by
// the other governance entities.
func (s *RDBConfigStore) GetTeam(ctx context.Context, id string, tx ...*gorm.DB) (*tables.TableTeam, error) {
	var team tables.TableTeam
	if err := s.ScopedDB(ctx, tx...).
		Select(teamSelectWithVKCount).
		Preload("Customer").Preload("Budgets").Preload("RateLimit").
		First(&team, "governance_teams.id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &team, nil
}

// GetTeamByName retrieves a team by name. When customerID is non-empty the lookup is scoped to that customer
func (s *RDBConfigStore) GetTeamByName(ctx context.Context, name string, customerID string) (*tables.TableTeam, error) {
	var team tables.TableTeam
	q := s.DB().WithContext(ctx).
		Select(teamSelectWithVKCount).
		Preload("Customer").Preload("Budgets").Preload("RateLimit").
		Where("name = ?", name)
	if customerID != "" {
		q = q.Where("customer_id = ?", customerID)
	}

	if err := q.First(&team).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &team, nil
}

// GetTeamBySourceID retrieves a team by its source ID.
func (s *RDBConfigStore) GetTeamBySourceID(ctx context.Context, sourceID string) (*tables.TableTeam, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, ErrNotFound
	}
	var team tables.TableTeam
	if err := s.DB().WithContext(ctx).
		Select(teamSelectWithVKCount).
		Preload("Customer").Preload("Budgets").Preload("RateLimit").
		Where("source_id = ?", sourceID).
		First(&team).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &team, nil
}

// CreateTeam creates a new team in the database.
func (s *RDBConfigStore) CreateTeam(ctx context.Context, team *tables.TableTeam, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(team).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateTeam updates an existing team in the database.
func (s *RDBConfigStore) UpdateTeam(ctx context.Context, team *tables.TableTeam, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// created_at is immutable: Save writes every column, so a caller passing a row it
	// didn't read from the DB (e.g. a config.json reload) would otherwise zero it out.
	// A missing row is not an error here — this also serves create-or-update callers,
	// so fall through to Save and let it insert.
	if team.ID != "" {
		var existing tables.TableTeam
		if err := txDB.WithContext(ctx).Select("created_at").First(&existing, "id = ?", team.ID).Error; err == nil {
			team.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	// Save would write the preloaded Customer back and copy its id over CustomerID, so a team
	// moved to another customer (or detached) would snap back; loaded virtual keys would likewise be
	// repointed at this team. Budgets and the rate limit are still saved with the team, which config
	// sync relies on for inline declarations.
	if err := txDB.WithContext(ctx).Omit("Customer", "VirtualKeys").Save(team).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// DeleteTeam deletes a team from the database.
// Owned budgets cascade via the governance_budgets.team_id FK.
// Rate limit is a sibling row (team holds a FK to it) — deleted explicitly.
func (s *RDBConfigStore) DeleteTeam(ctx context.Context, id string, tx ...*gorm.DB) error {
	if len(tx) == 0 || tx[0] == nil {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteTeam(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	var team tables.TableTeam
	if err := dbForUpdate(txDB.WithContext(ctx)).Preload("RateLimit").First(&team, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Set team_id to null for all virtual keys associated with the team
	if err := txDB.WithContext(ctx).Model(&tables.TableVirtualKey{}).Where("team_id = ?", id).Update("team_id", nil).Error; err != nil {
		return err
	}
	rateLimitID := team.RateLimitID
	// Delete the team - owned budgets cascade via FK on governance_budgets.team_id
	if err := txDB.WithContext(ctx).Delete(&tables.TableTeam{}, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Delete the team's rate limit if it exists
	if rateLimitID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetCustomers retrieves all customers from the database.
//
// When ctx carries a QueryScope, the query is narrowed to customers
// the caller is allowed to see.
func (s *RDBConfigStore) GetCustomers(ctx context.Context) ([]tables.TableCustomer, error) {
	var customers []tables.TableCustomer
	if err := preloadCustomerRelations(s.ScopedDB(ctx), "").
		Order("created_at ASC").
		Find(&customers).Error; err != nil {
		return nil, err
	}
	for i := range customers {
		customers[i].VirtualKeyCount = len(customers[i].VirtualKeys)
	}
	return customers, nil
}

// GetCustomersPaginated retrieves customers with pagination and optional
// search filtering.
//
// When ctx carries a QueryScope, the query is narrowed to customers
// the caller is allowed to see.
func (s *RDBConfigStore) GetCustomersPaginated(ctx context.Context, params CustomersQueryParams) ([]tables.TableCustomer, int64, error) {
	baseQuery := s.ScopedDB(ctx).Model(&tables.TableCustomer{})
	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(name) LIKE ?", search)
	}
	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}
	limit := params.Limit
	offset := params.Offset
	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	var customers []tables.TableCustomer
	if err := baseQuery.
		Preload("Budgets").
		Preload("RateLimit").
		Order("created_at ASC, id ASC").
		Offset(offset).Limit(limit).
		Find(&customers).Error; err != nil {
		return nil, 0, err
	}
	if err := s.attachCustomerVirtualKeyCounts(ctx, customers); err != nil {
		return nil, 0, err
	}
	if err := s.attachCustomerTeamCounts(ctx, customers); err != nil {
		return nil, 0, err
	}
	return customers, totalCount, nil
}

// GetCustomer retrieves a specific customer from the database.
//
// When ctx carries a QueryScope, a customer that doesn't satisfy the
// scope returns ErrNotFound; the caller cannot distinguish "doesn't
// exist" from "not visible," matching the leak-prevention contract
// used by the other governance entities.
func (s *RDBConfigStore) GetCustomer(ctx context.Context, id string, tx ...*gorm.DB) (*tables.TableCustomer, error) {
	var customer tables.TableCustomer
	if err := preloadCustomerRelations(s.ScopedDB(ctx, tx...), "").
		First(&customer, "governance_customers.id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	customer.VirtualKeyCount = len(customer.VirtualKeys)
	return &customer, nil
}

// CreateCustomer creates a new customer in the database.
func (s *RDBConfigStore) CreateCustomer(ctx context.Context, customer *tables.TableCustomer, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(customer).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateCustomer updates an existing customer in the database.
func (s *RDBConfigStore) UpdateCustomer(ctx context.Context, customer *tables.TableCustomer, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	// created_at is immutable: Save writes every column, so a caller passing a row it
	// didn't read from the DB (e.g. a config.json reload) would otherwise zero it out.
	// A missing row is not an error here — this also serves create-or-update callers,
	// so fall through to Save and let it insert.
	if customer.ID != "" {
		var existing tables.TableCustomer
		if err := txDB.WithContext(ctx).Select("created_at").First(&existing, "id = ?", customer.ID).Error; err == nil {
			customer.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	// Saving the loaded teams and virtual keys would repoint each one's customer_id at this
	// customer, including one that moved to another customer after this row was read. Budgets and
	// the rate limit are still saved with the customer, which config sync relies on for inline
	// declarations.
	if err := txDB.WithContext(ctx).Omit("Teams", "VirtualKeys").Save(customer).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// DeleteCustomer deletes a customer from the database.
func (s *RDBConfigStore) DeleteCustomer(ctx context.Context, id string, tx ...*gorm.DB) error {
	if len(tx) == 0 || tx[0] == nil {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteCustomer(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	var customer tables.TableCustomer
	if err := dbForUpdate(txDB.WithContext(ctx)).Preload("RateLimit").First(&customer, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Null out customer_id on associated VKs and teams before deleting the customer row.
	if err := txDB.WithContext(ctx).Model(&tables.TableVirtualKey{}).Where("customer_id = ?", id).Update("customer_id", nil).Error; err != nil {
		return err
	}
	// Set customer_id to null for all teams associated with the customer
	if err := txDB.WithContext(ctx).Model(&tables.TableTeam{}).Where("customer_id = ?", id).Update("customer_id", nil).Error; err != nil {
		return err
	}
	rateLimitID := customer.RateLimitID
	// Explicitly delete owned budgets before the customer row. FK cascades cannot
	// be relied on across all dialects for constraints added to pre-existing tables.
	if err := txDB.WithContext(ctx).Where("customer_id = ?", id).Delete(&tables.TableBudget{}).Error; err != nil {
		return err
	}
	if err := txDB.WithContext(ctx).Delete(&tables.TableCustomer{}, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if rateLimitID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetRateLimits retrieves all rate limits from the database.
func (s *RDBConfigStore) GetRateLimits(ctx context.Context) ([]tables.TableRateLimit, error) {
	var rateLimits []tables.TableRateLimit
	if err := s.DB().WithContext(ctx).Order("created_at ASC").Find(&rateLimits).Error; err != nil {
		return nil, err
	}
	return rateLimits, nil
}

// GetRateLimit retrieves a specific rate limit from the database.
func (s *RDBConfigStore) GetRateLimit(ctx context.Context, id string, tx ...*gorm.DB) (*tables.TableRateLimit, error) {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var rateLimit tables.TableRateLimit
	if err := txDB.WithContext(ctx).First(&rateLimit, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &rateLimit, nil
}

// CreateRateLimit creates a new rate limit in the database.
func (s *RDBConfigStore) CreateRateLimit(ctx context.Context, rateLimit *tables.TableRateLimit, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(rateLimit).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateRateLimit updates a rate limit in the database.
func (s *RDBConfigStore) UpdateRateLimit(ctx context.Context, rateLimit *tables.TableRateLimit, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateRateLimit(ctx, rateLimit, transaction)
		})
	}

	txDB := tx[0]
	if rateLimit.ID != "" {
		var existing tables.TableRateLimit
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", rateLimit.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		// Same ownership boundary as UpdateBudget: the four counters are advanced
		// by the governance dump path and UpdateRateLimitUsage, never by a
		// configuration write, which is why GenerateRateLimitHash excludes them.
		// The existing row is already read under the same lock that guards the
		// Save below, so this adds no new race window.
		rateLimit.TokenCurrentUsage = existing.TokenCurrentUsage
		rateLimit.TokenLastReset = existing.TokenLastReset
		rateLimit.RequestCurrentUsage = existing.RequestCurrentUsage
		rateLimit.RequestLastReset = existing.RequestLastReset
		// created_at is immutable: Save writes every column, so a caller passing a row
		// it didn't read from the DB (e.g. a config.json reload) would zero it out.
		rateLimit.CreatedAt = existing.CreatedAt
	}
	if err := txDB.WithContext(ctx).Save(rateLimit).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateRateLimits updates multiple rate limits in the database.
func (s *RDBConfigStore) UpdateRateLimits(ctx context.Context, rateLimits []*tables.TableRateLimit, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateRateLimits(ctx, rateLimits, transaction)
		})
	}

	txDB := tx[0]
	sortedRateLimits := append([]*tables.TableRateLimit(nil), rateLimits...)
	sort.Slice(sortedRateLimits, func(i, j int) bool { return sortedRateLimits[i].ID < sortedRateLimits[j].ID })
	for _, rl := range sortedRateLimits {
		if err := s.UpdateRateLimit(ctx, rl, txDB); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRateLimit deletes a rate limit from the database.
func (s *RDBConfigStore) DeleteRateLimit(ctx context.Context, id string, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteRateLimit(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	var existing tables.TableRateLimit
	if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", id).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// GetBudgets retrieves all budgets from the database.
func (s *RDBConfigStore) GetBudgets(ctx context.Context) ([]tables.TableBudget, error) {
	var budgets []tables.TableBudget
	if err := s.DB().WithContext(ctx).Order("created_at ASC").Find(&budgets).Error; err != nil {
		return nil, err
	}
	return budgets, nil
}

// GetBudget retrieves a specific budget from the database.
func (s *RDBConfigStore) GetBudget(ctx context.Context, id string, tx ...*gorm.DB) (*tables.TableBudget, error) {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var budget tables.TableBudget
	if err := txDB.WithContext(ctx).First(&budget, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &budget, nil
}

// GetVirtualKeyBudgets returns the budgets a virtual key holds through virtual_key_id, leaving out
// any a model config has taken over.
func (s *RDBConfigStore) GetVirtualKeyBudgets(ctx context.Context, virtualKeyID string, tx ...*gorm.DB) ([]tables.TableBudget, error) {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var budgets []tables.TableBudget
	if err := txDB.WithContext(ctx).Where("virtual_key_id = ? AND model_config_id IS NULL", virtualKeyID).Find(&budgets).Error; err != nil {
		return nil, err
	}
	return budgets, nil
}

// GetVirtualKeyProviderConfigBudgets returns the budgets a virtual key provider config holds through
// provider_config_id, leaving out any a model config has taken over.
func (s *RDBConfigStore) GetVirtualKeyProviderConfigBudgets(ctx context.Context, providerConfigID uint, tx ...*gorm.DB) ([]tables.TableBudget, error) {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	var budgets []tables.TableBudget
	if err := txDB.WithContext(ctx).Where("provider_config_id = ? AND model_config_id IS NULL", providerConfigID).Find(&budgets).Error; err != nil {
		return nil, err
	}
	return budgets, nil
}

// CreateBudget creates a new budget in the database.
func (s *RDBConfigStore) CreateBudget(ctx context.Context, budget *tables.TableBudget, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	if err := txDB.WithContext(ctx).Create(budget).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateBudgets updates multiple budgets in the database.
func (s *RDBConfigStore) UpdateBudgets(ctx context.Context, budgets []*tables.TableBudget, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateBudgets(ctx, budgets, transaction)
		})
	}

	txDB := tx[0]
	sortedBudgets := append([]*tables.TableBudget(nil), budgets...)
	sort.Slice(sortedBudgets, func(i, j int) bool { return sortedBudgets[i].ID < sortedBudgets[j].ID })
	for _, b := range sortedBudgets {
		if err := s.UpdateBudget(ctx, b, txDB); err != nil {
			return err
		}
	}
	return nil
}

// UpdateBudget updates a budget in the database.
func (s *RDBConfigStore) UpdateBudget(ctx context.Context, budget *tables.TableBudget, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateBudget(ctx, budget, transaction)
		})
	}

	txDB := tx[0]
	if budget.ID != "" {
		var existing tables.TableBudget
		if err := txDB.WithContext(ctx).First(&existing, "id = ?", budget.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		ownerBudget := *budget
		if ownerBudget.VirtualKeyID == nil {
			ownerBudget.VirtualKeyID = existing.VirtualKeyID
		}
		if ownerBudget.ProviderConfigID == nil {
			ownerBudget.ProviderConfigID = existing.ProviderConfigID
		}
		if ownerBudget.TeamID == nil {
			ownerBudget.TeamID = existing.TeamID
		}
		if ownerBudget.CustomerID == nil {
			ownerBudget.CustomerID = existing.CustomerID
		}
		if err := lockBudgetOwner(ctx, txDB, ownerBudget); err != nil {
			return err
		}
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", budget.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		// Usage accounting is runtime-owned, never authored by a configuration
		// write: it is advanced by the governance dump path and UpdateBudgetUsage,
		// which is why GenerateBudgetHash excludes both columns. Carrying them
		// forward is what stops a source_of_truth=config.json startup force-sync
		// from replaying the file row's zero values over live accounting — the
		// file declares max_limit and reset_duration, so a whole-row Save of it
		// would otherwise write current_usage=0 and a zero last_reset.
		//
		// Consequence: current_usage / last_reset in config.json are seed values
		// applied by CreateBudget on first import, and inert thereafter.
		budget.CurrentUsage = existing.CurrentUsage
		budget.LastReset = existing.LastReset
		// A write that names no owner at all keeps the business unit the row already has: a budget a
		// unit links by budget_id is written here naming no owner, and saving the row as given would
		// detach it from its unit with nothing on the unit's side to notice. A write that names any
		// owner is an ownership change and is applied as given.
		if budgetNamesNoOwner(budget) {
			budget.BusinessUnitID = existing.BusinessUnitID
		}
		// Preserve MC ownership if already migrated; config.json sync would otherwise revert it.
		if existing.ModelConfigID != nil {
			budget.ModelConfigID = existing.ModelConfigID
			budget.VirtualKeyID = nil
		}
		// Overrides are managed by the dedicated override path, not UpdateBudget;
		// carry them forward so partial updates can't wipe an active override.
		// The grant columns must travel with the derived remaining count: dropping
		// the anchor would leave a cycles override with no lifecycle, which
		// validateOverride rejects outright.
		budget.OverrideAmount = existing.OverrideAmount
		budget.OverrideMode = existing.OverrideMode
		budget.OverrideCyclesRemaining = existing.OverrideCyclesRemaining
		budget.OverrideCyclesTotal = existing.OverrideCyclesTotal
		budget.OverrideAnchorReset = existing.OverrideAnchorReset
	}
	if err := txDB.WithContext(ctx).Save(budget).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateBudgetOverride atomically updates only override columns so concurrent usage changes are preserved.
//
// The grant is anchored at the budget's current window boundary rather than at
// the persisted last_reset. Those differ by up to one reset-ticker interval,
// because a node advances last_reset in memory before the next dump flushes it,
// and anchoring one window behind would silently grant an extra window.
func (s *RDBConfigStore) UpdateBudgetOverride(ctx context.Context, id string, amount float64, mode tables.BudgetOverrideMode, cyclesTotal int, calendarAligned bool, tx ...*gorm.DB) (*tables.TableBudget, error) {
	if len(tx) == 0 {
		var updated *tables.TableBudget
		err := s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			var err error
			updated, err = s.UpdateBudgetOverride(ctx, id, amount, mode, cyclesTotal, calendarAligned, transaction)
			return err
		})
		return updated, err
	}

	txDB := tx[0].WithContext(ctx)
	var budget tables.TableBudget
	if err := dbForUpdate(txDB).First(&budget, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	// IsCalendarAligned is not persisted on the budget row and a bare First does
	// not fire the owner's AfterFind, so the caller has to supply it.
	budget.IsCalendarAligned = calendarAligned
	if err := budget.SetOverrideAt(amount, mode, cyclesTotal, budget.WindowStart(time.Now())); err != nil {
		return nil, err
	}
	if err := txDB.Session(&gorm.Session{SkipHooks: true}).Model(&tables.TableBudget{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"override_amount":           budget.OverrideAmount,
			"override_mode":             budget.OverrideMode,
			"override_cycles_remaining": budget.OverrideCyclesRemaining,
			"override_cycles_total":     budget.OverrideCyclesTotal,
			"override_anchor_reset":     budget.OverrideAnchorReset,
			"updated_at":                time.Now(),
		}).Error; err != nil {
		return nil, s.parseGormError(err)
	}
	if err := txDB.First(&budget, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &budget, nil
}

// DeleteBudget deletes a budget from the database.
func (s *RDBConfigStore) DeleteBudget(ctx context.Context, id string, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteBudget(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	var existing tables.TableBudget
	if err := txDB.WithContext(ctx).First(&existing, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := lockBudgetOwner(ctx, txDB, existing); err != nil {
		return err
	}
	if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := txDB.WithContext(ctx).Delete(&tables.TableBudget{}, "id = ?", id).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// RunInSavepoint runs fn inside a savepoint of tx and rolls back to it when fn fails, so a failed
// statement in fn does not abort tx on Postgres. A nil tx runs fn as is. Raw statements, since gorm's
// SavePoint drops the dialect's error and records any on tx itself, which would poison later calls.
func RunInSavepoint(ctx context.Context, tx *gorm.DB, name string, fn func() error) error {
	if tx == nil {
		return fn()
	}
	if err := tx.WithContext(ctx).Exec("SAVEPOINT " + name).Error; err != nil {
		return fmt.Errorf("failed to open savepoint %s: %w", name, err)
	}
	if err := fn(); err != nil {
		if rbErr := tx.WithContext(ctx).Exec("ROLLBACK TO SAVEPOINT " + name).Error; rbErr != nil {
			return errors.Join(err, fmt.Errorf("failed to roll back to savepoint %s: %w", name, rbErr))
		}
		return err
	}
	if err := tx.WithContext(ctx).Exec("RELEASE SAVEPOINT " + name).Error; err != nil {
		return fmt.Errorf("failed to release savepoint %s: %w", name, err)
	}
	return nil
}

// RowLockStrength is the row lock LockRowsInIDOrder takes.
type RowLockStrength string

const (
	// LockForUpdate is for writers that may delete the rows.
	LockForUpdate RowLockStrength = "UPDATE"
	// LockForNoKeyUpdate leaves FK checks (FOR KEY SHARE) on the rows unblocked.
	LockForNoKeyUpdate RowLockStrength = "NO KEY UPDATE"
)

// rowLockChunk bounds the ids one locking statement binds.
const rowLockChunk = 1000

// LockRowsInIDOrder locks the rows of table whose id is in ids, in byte order of id and in chunks, and
// returns the ids it locked. Every writer that locks governance rows through it takes them in the same
// order, so two transactions locking overlapping sets wait instead of deadlocking. COLLATE "C" makes the
// database order match Go's string order whatever the database collation.
//
// match, when set, narrows each chunk to the rows the caller will write: it gets the chunk's ids and
// returns a condition on the row (aliased t) with its args. A no-op returning nil outside Postgres, where
// the transaction already holds the database write lock, and for a nil tx or no ids.
func LockRowsInIDOrder(ctx context.Context, tx *gorm.DB, table string, ids []string, strength RowLockStrength, match func(chunk []string) (string, []any)) ([]string, error) {
	if tx == nil || tx.Dialector.Name() != "postgres" || len(ids) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var locked []string
	for start := 0; start < len(sorted); start += rowLockChunk {
		chunk := sorted[start:min(start+rowLockChunk, len(sorted))]
		query := "SELECT t.id FROM " + table + " AS t WHERE t.id IN ?"
		args := []any{chunk}
		if match != nil {
			cond, condArgs := match(chunk)
			query += " AND (" + cond + ")"
			args = append(args, condArgs...)
		}
		query += ` ORDER BY t.id COLLATE "C" FOR ` + string(strength) + " OF t"
		var chunkLocked []string
		if err := tx.WithContext(ctx).Raw(query, args...).Scan(&chunkLocked).Error; err != nil {
			return nil, fmt.Errorf("failed to lock %d rows of %s: %w", len(chunk), table, err)
		}
		locked = append(locked, chunkLocked...)
	}
	return locked, nil
}

// calendarAlignmentChunk bounds each IN list and VALUES batch, below SQLite's default limit on query variables.
const calendarAlignmentChunk = 500

// ownerAlignment reads calendar_aligned of the given rows of model by id.
func ownerAlignment(db *gorm.DB, model any, ids []string) (map[string]bool, error) {
	aligned := map[string]bool{}
	for chunk := range slices.Chunk(ids, calendarAlignmentChunk) {
		var rows []struct {
			ID              string
			CalendarAligned bool
		}
		if err := db.Model(model).Select("id", "calendar_aligned").Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			aligned[row.ID] = row.CalendarAligned
		}
	}
	return aligned, nil
}

// GetLimitCalendarAlignment reports, for each existing budget and rate limit, whether it follows an
// aligned owner: a budget its owner's calendar_aligned (a provider config's budget its key's), a rate
// limit whether any owner linking it is aligned. Rows that don't exist are left out of the maps. A nil
// tx (the mock store's transactions) reads nothing.
func GetLimitCalendarAlignment(ctx context.Context, tx *gorm.DB, budgetIDs, rateLimitIDs []string) (map[string]bool, map[string]bool, error) {
	if tx == nil {
		return nil, nil, nil
	}
	db := tx.WithContext(ctx)
	budgets, rateLimits := map[string]bool{}, map[string]bool{}

	type budgetOwners struct {
		ID               string
		TeamID           *string
		CustomerID       *string
		VirtualKeyID     *string
		ProviderConfigID *uint
		ModelConfigID    *string
	}
	var budgetRows []budgetOwners
	for chunk := range slices.Chunk(budgetIDs, calendarAlignmentChunk) {
		var rows []budgetOwners
		if err := db.Model(&tables.TableBudget{}).Select("id", "team_id", "customer_id", "virtual_key_id", "provider_config_id", "model_config_id").Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to read budget owners: %w", err)
		}
		budgetRows = append(budgetRows, rows...)
	}
	var teamIDs, customerIDs, keyIDs, modelConfigIDs []string
	var providerConfigIDs []uint
	for _, b := range budgetRows {
		if b.TeamID != nil {
			teamIDs = append(teamIDs, *b.TeamID)
		}
		if b.CustomerID != nil {
			customerIDs = append(customerIDs, *b.CustomerID)
		}
		if b.VirtualKeyID != nil {
			keyIDs = append(keyIDs, *b.VirtualKeyID)
		}
		if b.ModelConfigID != nil {
			modelConfigIDs = append(modelConfigIDs, *b.ModelConfigID)
		}
		if b.ProviderConfigID != nil {
			providerConfigIDs = append(providerConfigIDs, *b.ProviderConfigID)
		}
	}
	keyOfProviderConfig := map[uint]string{}
	for chunk := range slices.Chunk(providerConfigIDs, calendarAlignmentChunk) {
		var rows []struct {
			ID           uint
			VirtualKeyID string
		}
		if err := db.Model(&tables.TableVirtualKeyProviderConfig{}).Select("id", "virtual_key_id").Where("id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, nil, fmt.Errorf("failed to read provider configs of budgets: %w", err)
		}
		for _, row := range rows {
			keyOfProviderConfig[row.ID] = row.VirtualKeyID
			keyIDs = append(keyIDs, row.VirtualKeyID)
		}
	}
	teams, err := ownerAlignment(db, &tables.TableTeam{}, teamIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read team alignment: %w", err)
	}
	customers, err := ownerAlignment(db, &tables.TableCustomer{}, customerIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read customer alignment: %w", err)
	}
	keys, err := ownerAlignment(db, &tables.TableVirtualKey{}, keyIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read virtual key alignment: %w", err)
	}
	modelConfigs, err := ownerAlignment(db, &tables.TableModelConfig{}, modelConfigIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read model config alignment: %w", err)
	}
	for _, b := range budgetRows {
		budgets[b.ID] = (b.TeamID != nil && teams[*b.TeamID]) ||
			(b.CustomerID != nil && customers[*b.CustomerID]) ||
			(b.VirtualKeyID != nil && keys[*b.VirtualKeyID]) ||
			(b.ModelConfigID != nil && modelConfigs[*b.ModelConfigID]) ||
			(b.ProviderConfigID != nil && keys[keyOfProviderConfig[*b.ProviderConfigID]])
	}

	for chunk := range slices.Chunk(rateLimitIDs, calendarAlignmentChunk) {
		if err := rateLimitChunkAlignment(db, chunk, rateLimits); err != nil {
			return nil, nil, fmt.Errorf("failed to read rate limit alignment: %w", err)
		}
	}
	return budgets, rateLimits, nil
}

// rateLimitChunkAlignment records in aligned whether each existing rate limit of chunk is linked by an
// aligned owner. A provider config's rate limit follows its key.
func rateLimitChunkAlignment(db *gorm.DB, chunk []string, aligned map[string]bool) error {
	var existing []string
	if err := db.Model(&tables.TableRateLimit{}).Where("id IN ?", chunk).Pluck("id", &existing).Error; err != nil {
		return err
	}
	for _, id := range existing {
		aligned[id] = false
	}
	markLinked := func(linked []string) {
		for _, id := range linked {
			if _, ok := aligned[id]; ok {
				aligned[id] = true
			}
		}
	}
	for _, model := range []any{&tables.TableTeam{}, &tables.TableCustomer{}, &tables.TableVirtualKey{}, &tables.TableModelConfig{}} {
		var linked []string
		if err := db.Model(model).Where("rate_limit_id IN ? AND calendar_aligned = ?", chunk, true).Pluck("rate_limit_id", &linked).Error; err != nil {
			return err
		}
		markLinked(linked)
	}
	var linked []string
	if err := db.Model(&tables.TableVirtualKeyProviderConfig{}).
		Joins("JOIN governance_virtual_keys ON governance_virtual_keys.id = governance_virtual_key_provider_configs.virtual_key_id").
		Where("governance_virtual_key_provider_configs.rate_limit_id IN ? AND governance_virtual_keys.calendar_aligned = ?", chunk, true).
		Pluck("governance_virtual_key_provider_configs.rate_limit_id", &linked).Error; err != nil {
		return err
	}
	markLinked(linked)
	return nil
}

// forwardOnly scopes a re-anchoring write so its boundary column only moves forward. SQLite has no SQL
// guard: the row was read inside the transaction holding the database write lock, so the exact Go
// comparison in AdoptCalendarAlignment already decided it, and julianday() rounds to milliseconds and
// would reject a valid move just before the boundary.
func forwardOnly(db *gorm.DB, column string, boundary time.Time) *gorm.DB {
	if db.Dialector.Name() == "sqlite" {
		return db
	}
	return db.Where(column+" < ?", boundary)
}

// lockedInIDOrder scopes a read to lock its rows for update, in the order LockRowsInIDOrder takes them, so
// the re-anchoring read waits on the usage dump instead of deadlocking with it. No lock outside Postgres.
func lockedInIDOrder(db *gorm.DB) *gorm.DB {
	if db.Dialector.Name() != "postgres" {
		return db
	}
	// A string, since gorm's Order drops a clause.Expr without emitting ORDER BY.
	return dbForUpdate(db).Order(`id COLLATE "C"`)
}

// AdoptBudgetCalendarAlignment moves the open windows of the given budgets, whose owners just switched
// calendar alignment on, forward onto the calendar boundary keeping usage, as the API does for the same
// switch. last_reset never moves back. Returns how many rows moved; a nil tx (the mock store) moves none.
func AdoptBudgetCalendarAlignment(ctx context.Context, tx *gorm.DB, budgetIDs []string, now time.Time) (int, error) {
	if tx == nil {
		return 0, nil
	}
	return adoptBudgetCalendarAlignment(tx.WithContext(ctx), budgetIDs, now, tx.Dialector.Name() == "postgres")
}

// adoptBudgetCalendarAlignment reads each chunk of budgets once, then writes the moved ones in one
// UPDATE ... FROM (VALUES ...) when batch is set, or one UPDATE per row (SQLite).
func adoptBudgetCalendarAlignment(db *gorm.DB, budgetIDs []string, now time.Time, batch bool) (int, error) {
	moved := 0
	for chunk := range slices.Chunk(budgetIDs, calendarAlignmentChunk) {
		var budgets []tables.TableBudget
		if err := lockedInIDOrder(db).Where("id IN ?", chunk).Find(&budgets).Error; err != nil {
			return moved, fmt.Errorf("failed to read budgets: %w", err)
		}
		var adopted []tables.TableBudget
		for _, budget := range budgets {
			// Not persisted on the row; the owner has just switched it on.
			budget.IsCalendarAligned = true
			if !budget.AdoptCalendarAlignment(now) {
				continue
			}
			budget.RefreshOverrideCyclesRemaining()
			adopted = append(adopted, budget)
		}
		if len(adopted) == 0 {
			continue
		}
		if batch {
			n, err := adoptBudgetsInOneUpdate(db, adopted)
			if err != nil {
				return moved, err
			}
			moved += n
			continue
		}
		for _, budget := range adopted {
			result := forwardOnly(db.Session(&gorm.Session{SkipHooks: true}).Model(&tables.TableBudget{}), "last_reset", budget.LastReset).
				Where("id = ?", budget.ID).
				Updates(map[string]any{
					"last_reset":                budget.LastReset,
					"override_amount":           budget.OverrideAmount,
					"override_mode":             budget.OverrideMode,
					"override_cycles_remaining": budget.OverrideCyclesRemaining,
					"override_cycles_total":     budget.OverrideCyclesTotal,
					"override_anchor_reset":     budget.OverrideAnchorReset,
				})
			if result.Error != nil {
				return moved, fmt.Errorf("failed to re-anchor budget %s: %w", budget.ID, result.Error)
			}
			moved += int(result.RowsAffected)
		}
	}
	return moved, nil
}

// adoptBudgetsInOneUpdate writes the re-anchored budgets in one Postgres statement, each row under the same
// forward-only guard as the per-row path.
func adoptBudgetsInOneUpdate(db *gorm.DB, budgets []tables.TableBudget) (int, error) {
	rows := make([]string, 0, len(budgets))
	args := make([]any, 0, len(budgets)*7)
	for _, b := range budgets {
		rows = append(rows, "(?, ?::timestamptz, ?::double precision, ?::varchar, ?::bigint, ?::bigint, ?::timestamptz)")
		args = append(args, b.ID, b.LastReset, b.OverrideAmount, string(b.OverrideMode), b.OverrideCyclesRemaining, b.OverrideCyclesTotal, b.OverrideAnchorReset)
	}
	result := db.Exec(`UPDATE governance_budgets AS t SET last_reset = v.last_reset, override_amount = v.override_amount,
override_mode = v.override_mode, override_cycles_remaining = v.override_cycles_remaining,
override_cycles_total = v.override_cycles_total, override_anchor_reset = v.override_anchor_reset
FROM (VALUES `+strings.Join(rows, ", ")+`) AS v(id, last_reset, override_amount, override_mode, override_cycles_remaining, override_cycles_total, override_anchor_reset)
WHERE t.id = v.id AND t.last_reset < v.last_reset`, args...)
	if result.Error != nil {
		return 0, fmt.Errorf("failed to re-anchor %d budgets: %w", len(budgets), result.Error)
	}
	return int(result.RowsAffected), nil
}

// AdoptRateLimitCalendarAlignment is AdoptBudgetCalendarAlignment for rate limits: the token and request
// boundaries each move forward onto the calendar grid under their own guard, usage untouched.
func AdoptRateLimitCalendarAlignment(ctx context.Context, tx *gorm.DB, rateLimitIDs []string, now time.Time) (int, error) {
	if tx == nil {
		return 0, nil
	}
	return adoptRateLimitCalendarAlignment(tx.WithContext(ctx), rateLimitIDs, now, tx.Dialector.Name() == "postgres")
}

// adoptRateLimitCalendarAlignment mirrors adoptBudgetCalendarAlignment. A counter that did not move is
// passed with its stored boundary, so its guard keeps it as it is.
func adoptRateLimitCalendarAlignment(db *gorm.DB, rateLimitIDs []string, now time.Time, batch bool) (int, error) {
	moved := 0
	for chunk := range slices.Chunk(rateLimitIDs, calendarAlignmentChunk) {
		var rateLimits []tables.TableRateLimit
		if err := lockedInIDOrder(db).Where("id IN ?", chunk).Find(&rateLimits).Error; err != nil {
			return moved, fmt.Errorf("failed to read rate limits: %w", err)
		}
		var adopted, before []tables.TableRateLimit
		for _, rateLimit := range rateLimits {
			stored := rateLimit
			rateLimit.IsCalendarAligned = true
			if !rateLimit.AdoptCalendarAlignment(now) {
				continue
			}
			adopted = append(adopted, rateLimit)
			before = append(before, stored)
		}
		if len(adopted) == 0 {
			continue
		}
		if batch {
			n, err := adoptRateLimitsInOneUpdate(db, adopted)
			if err != nil {
				return moved, err
			}
			moved += n
			continue
		}
		for i, rateLimit := range adopted {
			rowMoved := false
			for _, column := range []struct {
				name          string
				before, after time.Time
			}{
				{"token_last_reset", before[i].TokenLastReset, rateLimit.TokenLastReset},
				{"request_last_reset", before[i].RequestLastReset, rateLimit.RequestLastReset},
			} {
				if column.after.Equal(column.before) {
					continue
				}
				result := forwardOnly(db.Session(&gorm.Session{SkipHooks: true}).Model(&tables.TableRateLimit{}), column.name, column.after).
					Where("id = ?", rateLimit.ID).
					Update(column.name, column.after)
				if result.Error != nil {
					return moved, fmt.Errorf("failed to re-anchor rate limit %s: %w", rateLimit.ID, result.Error)
				}
				rowMoved = rowMoved || result.RowsAffected > 0
			}
			if rowMoved {
				moved++
			}
		}
	}
	return moved, nil
}

// adoptRateLimitsInOneUpdate writes the re-anchored rate limits in one Postgres statement; each counter
// moves only forward, independently of the other.
func adoptRateLimitsInOneUpdate(db *gorm.DB, rateLimits []tables.TableRateLimit) (int, error) {
	rows := make([]string, 0, len(rateLimits))
	args := make([]any, 0, len(rateLimits)*3)
	for _, rl := range rateLimits {
		rows = append(rows, "(?, ?::timestamptz, ?::timestamptz)")
		args = append(args, rl.ID, rl.TokenLastReset, rl.RequestLastReset)
	}
	result := db.Exec(`UPDATE governance_rate_limits AS t SET
token_last_reset = CASE WHEN t.token_last_reset < v.token_last_reset THEN v.token_last_reset ELSE t.token_last_reset END,
request_last_reset = CASE WHEN t.request_last_reset < v.request_last_reset THEN v.request_last_reset ELSE t.request_last_reset END
FROM (VALUES `+strings.Join(rows, ", ")+`) AS v(id, token_last_reset, request_last_reset)
WHERE t.id = v.id AND (t.token_last_reset < v.token_last_reset OR t.request_last_reset < v.request_last_reset)`, args...)
	if result.Error != nil {
		return 0, fmt.Errorf("failed to re-anchor %d rate limits: %w", len(rateLimits), result.Error)
	}
	return int(result.RowsAffected), nil
}

// UpdateBudgetUsage updates only the current_usage field of a budget.
// Uses SkipHooks to avoid triggering BeforeSave validation since we're only updating usage.
func (s *RDBConfigStore) UpdateBudgetUsage(ctx context.Context, id string, currentUsage float64, tx ...*gorm.DB) error {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	result := db.WithContext(ctx).
		Session(&gorm.Session{SkipHooks: true}).
		Model(&tables.TableBudget{}).
		Where("id = ?", id).
		Update("current_usage", currentUsage)
	if result.Error != nil {
		return s.parseGormError(result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateRateLimitUsage updates only the usage fields of a rate limit.
// Uses SkipHooks to avoid triggering BeforeSave validation since we're only updating usage.
func (s *RDBConfigStore) UpdateRateLimitUsage(ctx context.Context, id string, tokenCurrentUsage int64, requestCurrentUsage int64, tx ...*gorm.DB) error {
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	result := db.WithContext(ctx).
		Session(&gorm.Session{SkipHooks: true}).
		Model(&tables.TableRateLimit{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"token_current_usage":   tokenCurrentUsage,
			"request_current_usage": requestCurrentUsage,
		})
	if result.Error != nil {
		return s.parseGormError(result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// loadRoutingRulesOrdered loads routing rules with Targets preloaded, using consistent ordering:
// rules by priority ASC, created_at DESC, id ASC; targets by weight DESC for deterministic ordering.
func (s *RDBConfigStore) loadRoutingRulesOrdered(ctx context.Context, dest *[]tables.TableRoutingRule, scopes ...func(*gorm.DB) *gorm.DB) error {
	return s.loadRoutingRulesOrderedFrom(ctx, nil, dest, scopes...)
}

// loadRoutingRulesOrderedFrom is loadRoutingRulesOrdered reading through tx when one is given.
func (s *RDBConfigStore) loadRoutingRulesOrderedFrom(ctx context.Context, tx *gorm.DB, dest *[]tables.TableRoutingRule, scopes ...func(*gorm.DB) *gorm.DB) error {
	// ScopedDB, not DB: routing-rule reads must honor any row-visibility
	// QueryScope stashed on ctx (the enterprise DAC wrapper attaches one for
	// request-driven reads). Background callers (engine bootstrap, cache
	// reloads on context.Background) carry no scope and stay unfiltered.
	q := s.ScopedDB(ctx, tx).
		Preload("Targets", func(db *gorm.DB) *gorm.DB {
			return db.Order("weight DESC").
				Order("COALESCE(provider, '') ASC").
				Order("COALESCE(model, '') ASC").
				Order("COALESCE(key_id, '') ASC")
		}).
		Order("priority ASC, created_at DESC, id ASC")
	for _, scope := range scopes {
		q = scope(q)
	}
	return q.Find(dest).Error
}

// GetRoutingRules retrieves all routing rules from the database.
func (s *RDBConfigStore) GetRoutingRules(ctx context.Context) ([]tables.TableRoutingRule, error) {
	var rules []tables.TableRoutingRule
	if err := s.loadRoutingRulesOrdered(ctx, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// GetRoutingRulesPaginated retrieves routing rules with pagination and optional search filtering.
//
// When ctx carries a QueryScope, the query is narrowed to rules the
// caller is allowed to see; rules with scope='global' are always
// included by the scope builder.
func (s *RDBConfigStore) GetRoutingRulesPaginated(ctx context.Context, params RoutingRulesQueryParams) ([]tables.TableRoutingRule, int64, error) {
	baseQuery := s.ScopedDB(ctx).Model(&tables.TableRoutingRule{})

	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(name) LIKE ? OR LOWER(cel_expression) LIKE ?", search, search)
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset

	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}

	if offset < 0 {
		offset = 0
	}

	var rules []tables.TableRoutingRule
	if err := baseQuery.
		Preload("Targets", func(db *gorm.DB) *gorm.DB {
			return db.Order("weight DESC").
				Order("COALESCE(provider, '') ASC").
				Order("COALESCE(model, '') ASC").
				Order("COALESCE(key_id, '') ASC")
		}).
		Order("priority ASC, created_at DESC, id ASC").
		Offset(offset).
		Limit(limit).
		Find(&rules).Error; err != nil {
		return nil, 0, err
	}
	return rules, totalCount, nil
}

// GetRoutingRulesByScope retrieves routing rules by scope and scope ID, ordered by priority ASC.
func (s *RDBConfigStore) GetRoutingRulesByScope(ctx context.Context, scope string, scopeID string) ([]tables.TableRoutingRule, error) {
	if scope != "global" && scopeID == "" {
		return nil, fmt.Errorf("scopeID is required for non-global scope %q", scope)
	}
	var rules []tables.TableRoutingRule
	scopeFilter := func(q *gorm.DB) *gorm.DB {
		if scope == "global" {
			return q.Where("scope = ?", "global")
		}
		return q.Where("scope = ? AND scope_id = ?", scope, scopeID)
	}
	if err := s.loadRoutingRulesOrdered(ctx, &rules, scopeFilter, func(q *gorm.DB) *gorm.DB {
		return q.Where("enabled = ?", true)
	}); err != nil {
		return nil, err
	}
	return rules, nil
}

// GetRoutingRule retrieves a specific routing rule by ID.
func (s *RDBConfigStore) GetRoutingRule(ctx context.Context, id string) (*tables.TableRoutingRule, error) {
	var rules []tables.TableRoutingRule
	if err := s.loadRoutingRulesOrdered(ctx, &rules, func(q *gorm.DB) *gorm.DB {
		return q.Where("id = ?", id)
	}); err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return nil, ErrNotFound
	}
	return &rules[0], nil
}

// GetRedactedRoutingRules retrieves redacted routing rules from the database.
func (s *RDBConfigStore) GetRedactedRoutingRules(ctx context.Context, ids []string) ([]tables.TableRoutingRule, error) {
	var routingRules []tables.TableRoutingRule

	if len(ids) > 0 {
		err := s.DB().WithContext(ctx).Select("id, name, description, enabled").Where("id IN ?", ids).Find(&routingRules).Error
		if err != nil {
			return nil, err
		}
	} else {
		err := s.DB().WithContext(ctx).Select("id, name, description, enabled").Find(&routingRules).Error
		if err != nil {
			return nil, err
		}
	}
	return routingRules, nil
}

// CreateRoutingRule creates a new routing rule in the database.
func (s *RDBConfigStore) CreateRoutingRule(ctx context.Context, rule *tables.TableRoutingRule, tx ...*gorm.DB) error {
	database := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		database = tx[0]
	}

	// Validate scopeID is required for non-global scope
	if rule.Scope != "" && rule.Scope != "global" && rule.ScopeID == nil {
		return fmt.Errorf("scopeID is required for non-global scope '%s'", rule.Scope)
	}

	// Check if there is already a routing rule with the same priority for the same scope+scopeID
	var count int64
	query := database.WithContext(ctx).Where("scope = ? AND priority = ? AND id != ?", rule.Scope, rule.Priority, rule.ID)
	if rule.ScopeID != nil {
		query = query.Where("scope_id = ?", *rule.ScopeID)
	} else {
		query = query.Where("scope_id IS NULL")
	}
	if err := query.Model(&tables.TableRoutingRule{}).Count(&count).Error; err != nil {
		return s.parseGormError(err)
	}
	if count > 0 {
		if rule.ScopeID != nil {
			return fmt.Errorf("routing rule with priority %d %w for scope '%s' with scope ID '%s'", rule.Priority, ErrRoutingRulePriorityTaken, rule.Scope, *rule.ScopeID)
		}
		return fmt.Errorf("routing rule with priority %d %w for scope '%s'", rule.Priority, ErrRoutingRulePriorityTaken, rule.Scope)
	}

	return s.parseGormError(database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		targets := rule.Targets
		rule.Targets = nil
		if err := tx.Omit("Targets").Create(rule).Error; err != nil {
			return err
		}
		rule.Targets = targets

		for i := range rule.Targets {
			rule.Targets[i].RuleID = rule.ID
			if err := tx.Create(&rule.Targets[i]).Error; err != nil {
				return err
			}
		}
		return nil
	}))
}

// UpdateRoutingRule updates an existing routing rule in the database.
// It enforces the same unique-priority-per-scope invariant as CreateRoutingRule.
func (s *RDBConfigStore) UpdateRoutingRule(ctx context.Context, rule *tables.TableRoutingRule, tx ...*gorm.DB) error {
	database := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		database = tx[0]
	}

	// Validate scopeID is required for non-global scope
	if rule.Scope != "" && rule.Scope != "global" && rule.ScopeID == nil {
		return fmt.Errorf("scopeID is required for non-global scope '%s'", rule.Scope)
	}

	return s.parseGormError(database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableRoutingRule
		if err := dbForUpdate(tx).First(&existing, "id = ?", rule.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		// Check for another tables.TableRoutingRule with same scope (Scope + ScopeID) and Priority but different ID
		var count int64
		query := tx.Where("scope = ? AND priority = ? AND id != ?", rule.Scope, rule.Priority, rule.ID)
		if rule.ScopeID != nil {
			query = query.Where("scope_id = ?", *rule.ScopeID)
		} else {
			query = query.Where("scope_id IS NULL")
		}
		if err := query.Model(&tables.TableRoutingRule{}).Count(&count).Error; err != nil {
			return s.parseGormError(err)
		}
		if count > 0 {
			if rule.ScopeID != nil {
				return fmt.Errorf("routing rule with priority %d %w for scope '%s' with scope ID '%s'", rule.Priority, ErrRoutingRulePriorityTaken, rule.Scope, *rule.ScopeID)
			}
			return fmt.Errorf("routing rule with priority %d %w for scope '%s'", rule.Priority, ErrRoutingRulePriorityTaken, rule.Scope)
		}

		targets := rule.Targets
		rule.Targets = nil
		// created_at is immutable: Save writes every column, so a caller passing a rule it
		// didn't read from the DB would otherwise zero it out. Always keep the persisted value.
		rule.CreatedAt = existing.CreatedAt
		// enabled is NOT NULL with a DB default, and Save writes a nil Enabled as NULL.
		// An omitted value keeps the persisted state.
		if rule.Enabled == nil {
			rule.Enabled = existing.Enabled
		}
		if err := tx.Omit("Targets").Save(rule).Error; err != nil {
			return err
		}
		rule.Targets = targets

		if err := tx.Where("rule_id = ?", rule.ID).Delete(&tables.TableRoutingTarget{}).Error; err != nil {
			return err
		}
		for i := range rule.Targets {
			rule.Targets[i].RuleID = rule.ID
			if err := tx.Create(&rule.Targets[i]).Error; err != nil {
				return err
			}
		}
		return nil
	}))
}

// SyncRoutingRules applies a batch of routing rule creates and updates atomically, deferring the
// unique-priority-per-scope check until every rule is written. This lets a valid permutation (e.g.
// swapping two rules' priorities) succeed despite a transient intermediate collision, while a
// genuine end-state duplicate still errors. Used by config-file reloads that apply many rules at once.
func (s *RDBConfigStore) SyncRoutingRules(ctx context.Context, toAdd []tables.TableRoutingRule, toUpdate []tables.TableRoutingRule, tx ...*gorm.DB) error {
	database := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		database = tx[0]
	}

	// Validate scopeID is required for non-global scope (same guard as CreateRoutingRule/UpdateRoutingRule).
	for _, list := range [][]tables.TableRoutingRule{toAdd, toUpdate} {
		for i := range list {
			if list[i].Scope != "" && list[i].Scope != "global" && list[i].ScopeID == nil {
				return fmt.Errorf("scopeID is required for non-global scope '%s'", list[i].Scope)
			}
		}
	}

	type scopeRef struct {
		scope   string
		scopeID *string
	}

	return s.parseGormError(database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		seen := make(map[string]bool)
		scopes := make([]scopeRef, 0, len(toAdd)+len(toUpdate))
		record := func(rule *tables.TableRoutingRule) {
			key := rule.Scope
			if rule.ScopeID != nil {
				key += "\x00" + *rule.ScopeID
			}
			if !seen[key] {
				seen[key] = true
				scopes = append(scopes, scopeRef{scope: rule.Scope, scopeID: rule.ScopeID})
			}
		}

		putTargets := func(rule *tables.TableRoutingRule) error {
			for i := range rule.Targets {
				rule.Targets[i].RuleID = rule.ID
				if err := tx.Create(&rule.Targets[i]).Error; err != nil {
					return err
				}
			}
			return nil
		}

		// Insert new rules.
		for i := range toAdd {
			rule := &toAdd[i]
			targets := rule.Targets
			rule.Targets = nil
			if err := tx.Omit("Targets").Create(rule).Error; err != nil {
				return err
			}
			rule.Targets = targets
			if err := putTargets(rule); err != nil {
				return err
			}
			record(rule)
		}

		// Update changed rules and replace their targets.
		for i := range toUpdate {
			rule := &toUpdate[i]
			var existing tables.TableRoutingRule
			if err := dbForUpdate(tx).First(&existing, "id = ?", rule.ID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrNotFound
				}
				return err
			}
			targets := rule.Targets
			rule.Targets = nil
			// Rules in toUpdate come from config.json, which carries no created_at; GORM's Save
			// selects every column, so an unset CreatedAt would overwrite the original insert
			// timestamp with the zero time. Carry the persisted value forward.
			rule.CreatedAt = existing.CreatedAt
			// config.json rules usually omit "enabled"; keep the persisted value instead of
			// letting Save write NULL into the NOT NULL column.
			if rule.Enabled == nil {
				rule.Enabled = existing.Enabled
			}
			if err := tx.Omit("Targets").Save(rule).Error; err != nil {
				return err
			}
			rule.Targets = targets
			if err := tx.Where("rule_id = ?", rule.ID).Delete(&tables.TableRoutingTarget{}).Error; err != nil {
				return err
			}
			if err := putTargets(rule); err != nil {
				return err
			}
			record(rule)
		}

		// Deferred invariant: no two rules may share a priority within a scope's final state.
		for _, sc := range scopes {
			q := tx.Model(&tables.TableRoutingRule{}).Where("scope = ?", sc.scope)
			if sc.scopeID != nil {
				q = q.Where("scope_id = ?", *sc.scopeID)
			} else {
				q = q.Where("scope_id IS NULL")
			}
			var dup []int
			if err := q.Group("priority").Having("COUNT(*) > 1").Pluck("priority", &dup).Error; err != nil {
				return err
			}
			if len(dup) > 0 {
				if sc.scopeID != nil {
					return fmt.Errorf("routing rule with priority %d already exists for scope '%s' with scopeID '%s'", dup[0], sc.scope, *sc.scopeID)
				}
				return fmt.Errorf("routing rule with priority %d already exists for scope '%s'", dup[0], sc.scope)
			}
		}
		return nil
	}))
}

// DeleteRoutingRule deletes a routing rule and its targets from the database.
func (s *RDBConfigStore) DeleteRoutingRule(ctx context.Context, id string, tx ...*gorm.DB) error {
	database := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		database = tx[0]
	}

	return s.parseGormError(database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableRoutingRule
		if err := dbForUpdate(tx).First(&existing, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := tx.Where("rule_id = ?", id).Delete(&tables.TableRoutingTarget{}).Error; err != nil {
			return err
		}
		result := tx.Delete(&tables.TableRoutingRule{}, "id = ?", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	}))
}

// GetModelConfigs retrieves all model configs from the database.
func (s *RDBConfigStore) GetModelConfigs(ctx context.Context) ([]tables.TableModelConfig, error) {
	var allModelConfigs []tables.TableModelConfig
	lastID := ""
	hasCursor := false

	for {
		var page []tables.TableModelConfig
		query := s.DB().WithContext(ctx).Preload("Budgets").Preload("Budget").Preload("RateLimit")
		if hasCursor {
			query = query.Where("governance_model_configs.id > ?", lastID)
		}
		if err := query.
			Order("governance_model_configs.id ASC").
			Limit(modelConfigInternalPageSize).
			Find(&page).Error; err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return allModelConfigs, nil
		}
		allModelConfigs = append(allModelConfigs, page...)
		lastID = page[len(page)-1].ID
		hasCursor = true
		if len(page) < modelConfigInternalPageSize {
			return allModelConfigs, nil
		}
	}
}

// modelConfigScopeIDChunkSize is how many scope ids GetModelConfigsByScopeAndScopeIDs
// reads per statement. The id list itself binds as one parameter; the chunk bounds
// how many configs one read can return before its relations are loaded.
var modelConfigScopeIDChunkSize = 1000

// modelConfigPreloadBatchSize is the most model configs whose relations are loaded
// in one statement, keeping each relation read well under the 30,000-parameter
// budget even on dialects where the id list is not bound as a single parameter.
var modelConfigPreloadBatchSize = 10000

// GetModelConfigsByScopeAndScopeIDs retrieves model configs for a specific scope limited to the given scope IDs.
// Pass tx to read through a caller's transaction and see its uncommitted writes.
func (s *RDBConfigStore) GetModelConfigsByScopeAndScopeIDs(ctx context.Context, scope string, scopeIDs []string, tx ...*gorm.DB) ([]tables.TableModelConfig, error) {
	if len(scopeIDs) == 0 {
		return nil, nil
	}
	// A repeated id would land in two chunks and return its configs twice; one
	// IN list over the whole slice returned each row once. Keep first-seen order.
	seen := make(map[string]struct{}, len(scopeIDs))
	unique := make([]string, 0, len(scopeIDs))
	for _, id := range scopeIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	scopeIDs = unique
	txDB := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		txDB = tx[0]
	}
	db := txDB.WithContext(ctx)
	var modelConfigs []tables.TableModelConfig
	// scope_id binds as one parameter per chunk, and the relations load below in
	// batches, so neither the id list nor a large result can push a statement past
	// the dialect's bind-parameter limit. Rows keep the per-chunk read order.
	for start := 0; start < len(scopeIDs); start += modelConfigScopeIDChunkSize {
		end := min(start+modelConfigScopeIDChunkSize, len(scopeIDs))
		inClause, arg := queryscope.InStrings(db, "scope_id", scopeIDs[start:end])
		var chunk []tables.TableModelConfig
		if err := db.Where("scope = ?", scope).Where(inClause, arg).Find(&chunk).Error; err != nil {
			return nil, err
		}
		for bStart := 0; bStart < len(chunk); bStart += modelConfigPreloadBatchSize {
			bEnd := min(bStart+modelConfigPreloadBatchSize, len(chunk))
			if err := loadModelConfigRelations(db, chunk[bStart:bEnd]); err != nil {
				return nil, err
			}
		}
		modelConfigs = append(modelConfigs, chunk...)
	}
	return modelConfigs, nil
}

// loadModelConfigRelations attaches Budgets, the legacy Budget and RateLimit to
// configs, exactly what Preload("Budgets").Preload("Budget").Preload("RateLimit")
// loads, but binds each id list as a single parameter instead of one per row. It
// then re-applies the calendar-alignment stamp AfterFind would have applied had
// the budgets been present when the configs were scanned.
func loadModelConfigRelations(db *gorm.DB, configs []tables.TableModelConfig) error {
	if len(configs) == 0 {
		return nil
	}
	configIDs := make([]string, 0, len(configs))
	var budgetIDs, rateLimitIDs []string
	seenBudget := make(map[string]struct{})
	seenRateLimit := make(map[string]struct{})
	for i := range configs {
		configIDs = append(configIDs, configs[i].ID)
		if id := configs[i].BudgetID; id != nil {
			if _, ok := seenBudget[*id]; !ok {
				seenBudget[*id] = struct{}{}
				budgetIDs = append(budgetIDs, *id)
			}
		}
		if id := configs[i].RateLimitID; id != nil {
			if _, ok := seenRateLimit[*id]; !ok {
				seenRateLimit[*id] = struct{}{}
				rateLimitIDs = append(rateLimitIDs, *id)
			}
		}
	}

	var owned []tables.TableBudget
	if err := db.Where(queryscope.InStrings(db, "model_config_id", configIDs)).Find(&owned).Error; err != nil {
		return err
	}
	ownedByConfig := make(map[string][]tables.TableBudget, len(configs))
	for _, b := range owned {
		if b.ModelConfigID != nil {
			ownedByConfig[*b.ModelConfigID] = append(ownedByConfig[*b.ModelConfigID], b)
		}
	}

	legacyBudgets := make(map[string]tables.TableBudget, len(budgetIDs))
	if len(budgetIDs) > 0 {
		var rows []tables.TableBudget
		if err := db.Where(queryscope.InStrings(db, "id", budgetIDs)).Find(&rows).Error; err != nil {
			return err
		}
		for _, b := range rows {
			legacyBudgets[b.ID] = b
		}
	}

	rateLimits := make(map[string]tables.TableRateLimit, len(rateLimitIDs))
	if len(rateLimitIDs) > 0 {
		var rows []tables.TableRateLimit
		if err := db.Where(queryscope.InStrings(db, "id", rateLimitIDs)).Find(&rows).Error; err != nil {
			return err
		}
		for _, rl := range rows {
			rateLimits[rl.ID] = rl
		}
	}

	for i := range configs {
		mc := &configs[i]
		mc.Budgets = ownedByConfig[mc.ID]
		if mc.BudgetID != nil {
			if b, ok := legacyBudgets[*mc.BudgetID]; ok {
				mc.Budget = &b
			}
		}
		if mc.RateLimitID != nil {
			if rl, ok := rateLimits[*mc.RateLimitID]; ok {
				mc.RateLimit = &rl
			}
		}
		tables.StampCalendarAlignment(mc.CalendarAligned, mc.Budgets, nil)
	}
	return nil
}

// GetProviderGovernanceModelConfigs retrieves the wildcard "all models on a provider" configs
func (s *RDBConfigStore) GetProviderGovernanceModelConfigs(ctx context.Context) ([]tables.TableModelConfig, error) {
	var modelConfigs []tables.TableModelConfig
	if err := s.DB().WithContext(ctx).
		Preload("Budgets").Preload("Budget").Preload("RateLimit").
		Where("scope = ? AND model_name = ? AND provider IS NOT NULL", tables.ModelConfigScopeGlobal, tables.ModelConfigAllModels).
		Find(&modelConfigs).Error; err != nil {
		return nil, err
	}
	return modelConfigs, nil
}

// GetModelConfigsPaginated retrieves model configs with pagination, filtering, and search support.
func (s *RDBConfigStore) GetModelConfigsPaginated(ctx context.Context, params ModelConfigsQueryParams) ([]tables.TableModelConfig, int64, error) {
	baseQuery := s.ScopedDB(ctx).Model(&tables.TableModelConfig{})

	if params.Search != "" {
		search := "%" + strings.ToLower(params.Search) + "%"
		baseQuery = baseQuery.Where("LOWER(model_name) LIKE ?", search)
	}
	// Scope (deprecated, single) and Scopes are OR-ed together, so a caller still
	// setting only Scope filters exactly as it always did.
	if scopes := params.effectiveScopes(); len(scopes) == 1 {
		baseQuery = baseQuery.Where("scope = ?", scopes[0])
	} else if len(scopes) > 1 {
		baseQuery = baseQuery.Where("scope IN ?", scopes)
	}
	if params.ScopeID != "" {
		baseQuery = baseQuery.Where("scope_id = ?", params.ScopeID)
	}
	if params.Provider != "" {
		baseQuery = baseQuery.Where("provider = ?", params.Provider)
	}

	var totalCount int64
	if err := baseQuery.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	limit := params.Limit
	offset := params.Offset

	if limit <= 0 {
		limit = 25
	} else if limit > 100 {
		limit = 100
	}

	if offset < 0 {
		offset = 0
	}

	var modelConfigs []tables.TableModelConfig
	if err := baseQuery.
		Preload("Budgets").
		Preload("Budget").
		Preload("RateLimit").
		Order("created_at DESC, id DESC").
		Offset(offset).
		Limit(limit).
		Find(&modelConfigs).Error; err != nil {
		return nil, 0, err
	}
	return modelConfigs, totalCount, nil
}

// GetModelConfig retrieves a specific model config from the database by its identity:
// scope, optional scope ID, model name, and optional provider.
func (s *RDBConfigStore) GetModelConfig(ctx context.Context, scope string, scopeID *string, modelName string, provider *string) (*tables.TableModelConfig, error) {
	var modelConfig tables.TableModelConfig
	query := s.DB().WithContext(ctx).Where("model_name = ?", modelName).Where("scope = ?", scope)
	if scopeID != nil {
		query = query.Where("scope_id = ?", *scopeID)
	} else {
		query = query.Where("scope_id IS NULL")
	}
	if provider != nil {
		query = query.Where("provider = ?", *provider)
	} else {
		query = query.Where("provider IS NULL")
	}
	if err := query.Preload("Budgets").Preload("Budget").Preload("RateLimit").First(&modelConfig).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &modelConfig, nil
}

// GetModelConfigByID retrieves a specific model config from the database by ID. It reads
// through ScopedDB, so a caller whose row visibility is restricted reads a config it may not
// see as not found.
func (s *RDBConfigStore) GetModelConfigByID(ctx context.Context, id string) (*tables.TableModelConfig, error) {
	var modelConfig tables.TableModelConfig
	if err := s.ScopedDB(ctx).Preload("Budgets").Preload("Budget").Preload("RateLimit").First(&modelConfig, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &modelConfig, nil
}

// deleteModelConfigsWhere deletes every model config matching the given condition,
// along with the budgets and rate-limits those configs own. It is the single source
// of truth for tearing down model configs when their owner (a virtual key, provider,
// user, …) is removed — every owner-delete path funnels through here so the cleanup,
// including the easy-to-forget preload of multi-budget rows, lives in exactly one place.
//
// Owned budgets are gathered from BOTH the active Budgets slice (owned via
// ModelConfigID) and the legacy single BudgetID column. Deletion happens by
// snapshotted ID rather than re-running the WHERE clause, so a concurrent
// CreateModelConfig that lands between the snapshot and the delete can't leave its
// owned budget/rate-limit rows dangling. The snapshot is taken FOR UPDATE
// (mirroring DeleteModelConfig) so a concurrent UpdateModelConfig can't swap
// BudgetID/RateLimitID after the IDs are collected; rows are locked in stable id
// order to keep concurrent deleters deadlock-free. Configs are removed before
// their owned rows, matching DeleteModelConfig's order.
//
// A provider can own more model configs than a statement can bind parameters for,
// so every id list below travels as one bound parameter (queryscope.InStrings).
// That is also why the owned budgets are loaded by an explicit query instead of
// Preload("Budgets"), which would bind one parameter per config. The query runs
// unlocked, exactly like the preload it replaces.
func (s *RDBConfigStore) deleteModelConfigsWhere(ctx context.Context, txDB *gorm.DB, query string, args ...any) error {
	var modelConfigs []tables.TableModelConfig
	if err := dbForUpdate(txDB.WithContext(ctx)).Order("id").Where(query, args...).Find(&modelConfigs).Error; err != nil {
		return err
	}
	if len(modelConfigs) == 0 {
		return nil
	}

	mcIDs := make([]string, 0, len(modelConfigs))
	budgetIDs := make([]string, 0, len(modelConfigs))
	rateLimitIDs := make([]string, 0, len(modelConfigs))
	for i := range modelConfigs {
		mcIDs = append(mcIDs, modelConfigs[i].ID)
	}
	var ownedBudgetIDs []string
	if err := txDB.WithContext(ctx).Model(&tables.TableBudget{}).
		Where(queryscope.InStrings(txDB, "model_config_id", mcIDs)).
		Pluck("id", &ownedBudgetIDs).Error; err != nil {
		return err
	}
	budgetIDs = append(budgetIDs, ownedBudgetIDs...)
	for i := range modelConfigs {
		if modelConfigs[i].BudgetID != nil {
			budgetIDs = append(budgetIDs, *modelConfigs[i].BudgetID)
		}
		if modelConfigs[i].RateLimitID != nil {
			rateLimitIDs = append(rateLimitIDs, *modelConfigs[i].RateLimitID)
		}
	}

	if err := txDB.WithContext(ctx).Where(queryscope.InStrings(txDB, "id", mcIDs)).Delete(&tables.TableModelConfig{}).Error; err != nil {
		return err
	}
	if len(budgetIDs) > 0 {
		if err := txDB.WithContext(ctx).Where(queryscope.InStrings(txDB, "id", budgetIDs)).Delete(&tables.TableBudget{}).Error; err != nil {
			return err
		}
	}
	if len(rateLimitIDs) > 0 {
		if err := txDB.WithContext(ctx).Where(queryscope.InStrings(txDB, "id", rateLimitIDs)).Delete(&tables.TableRateLimit{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteModelConfigsForScope removes all model configs targeting a given scope owner
// (e.g. scope=virtual_key, scopeID=<vk id>) along with their owned budgets/rate-limits.
// Thin wrapper over deleteModelConfigsWhere for the scope/scope_id axis. Exported so
// out-of-package owner-delete paths (e.g. the enterprise user-deletion flow cleaning up
// scope=user configs) funnel through the same cleanup instead of reimplementing it.
func (s *RDBConfigStore) DeleteModelConfigsForScope(ctx context.Context, txDB *gorm.DB, scope, scopeID string) error {
	// The tx is required (not variadic) on purpose: this cleanup must be atomic
	// with the owner's delete. Guard against nil rather than falling back to
	// s.DB(), which would silently run the cleanup outside that transaction.
	if txDB == nil {
		return fmt.Errorf("DeleteModelConfigsForScope requires the owner-delete transaction, got nil tx")
	}
	return s.deleteModelConfigsWhere(ctx, txDB, "scope = ? AND scope_id = ?", scope, scopeID)
}

// GetModelConfigsForScope loads all model configs (and their Budgets/RateLimit) targeting a given
// scope owner within txDB. The tx is required, not variadic, for the same reason as
// DeleteModelConfigsForScope: a caller reading and writing the same scope owner in one transaction
// (e.g. tearing down and recreating its configs) needs to see its own uncommitted writes, which
// s.DB() outside the transaction cannot.
func (s *RDBConfigStore) GetModelConfigsForScope(ctx context.Context, txDB *gorm.DB, scope, scopeID string) ([]tables.TableModelConfig, error) {
	if txDB == nil {
		return nil, fmt.Errorf("GetModelConfigsForScope requires the caller's transaction, got nil tx")
	}
	var modelConfigs []tables.TableModelConfig
	if err := txDB.WithContext(ctx).Preload("Budgets").Preload("RateLimit").
		Where("scope = ? AND scope_id = ?", scope, scopeID).
		Find(&modelConfigs).Error; err != nil {
		return nil, err
	}
	return modelConfigs, nil
}

// CreateModelConfig creates a new model config in the database.
func (s *RDBConfigStore) CreateModelConfig(ctx context.Context, modelConfig *tables.TableModelConfig, tx ...*gorm.DB) error {
	// Locking the scope owner and inserting the config must be atomic, so wrap in a
	// transaction when the caller didn't supply one.
	if len(tx) == 0 || tx[0] == nil {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.CreateModelConfig(ctx, modelConfig, transaction)
		})
	}
	txDB := tx[0]

	// Serialize against deletion of the scope owner. A scoped config's scope_id carries
	// no FK, so without this a CreateModelConfig for scope=virtual_key could commit just
	// after a concurrent DeleteVirtualKey, leaving the config (and its owned budgets/
	// rate-limits) pointing at a virtual key that no longer exists. Locking the owner row
	// makes the two transactions mutually exclusive and surfaces an already-deleted owner
	// as ErrNotFound. Callers that create owner-scoped configs must create the owner first.
	if err := s.lockModelConfigScopeOwner(ctx, txDB, modelConfig); err != nil {
		return err
	}

	if err := txDB.WithContext(ctx).Create(modelConfig).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// lockModelConfigScopeOwner takes a FOR UPDATE lock on the row a scoped model config
// targets and confirms it still exists, returning ErrNotFound when the owner is gone.
// Global configs (no scope owner) are a no-op. Only scopes whose owner table lives in
// this store are locked; other scopes (e.g. the enterprise "user" scope, whose owner
// table is out of package) are the responsibility of their own create path. The lock is
// FOR UPDATE on Postgres and a plain existence check on SQLite (whose writer
// serialization already prevents the interleave), mirroring lockBudgetOwner.
//
// Provider-bound configs (any scope) are additionally serialized against
// DeleteProvider, which tears down every config matching the provider column. The
// provider row is optional — providers may be env-configured with no DB row — so
// absence is tolerated rather than treated as a missing owner.
func (s *RDBConfigStore) lockModelConfigScopeOwner(ctx context.Context, txDB *gorm.DB, mc *tables.TableModelConfig) error {
	if mc == nil {
		return nil
	}
	if mc.Provider != nil && *mc.Provider != "" {
		var provider tables.TableProvider
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&provider, "name = ?", *mc.Provider).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	if mc.ScopeID == nil || *mc.ScopeID == "" {
		return nil
	}
	switch mc.Scope {
	case tables.ModelConfigScopeVirtualKey:
		var vk tables.TableVirtualKey
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&vk, "id = ?", *mc.ScopeID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
	}
	return nil
}

// UpdateModelConfig updates a model config in the database.
func (s *RDBConfigStore) UpdateModelConfig(ctx context.Context, modelConfig *tables.TableModelConfig, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateModelConfig(ctx, modelConfig, transaction)
		})
	}

	txDB := tx[0]
	if modelConfig.ID != "" {
		var existing tables.TableModelConfig
		if err := dbForUpdate(txDB.WithContext(ctx)).First(&existing, "id = ?", modelConfig.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		// created_at is immutable: Save writes every column, so a caller passing a row
		// it didn't read from the DB (e.g. a config.json reload) would zero it out.
		modelConfig.CreatedAt = existing.CreatedAt
	}
	// Omit associations: budgets (has-many via ModelConfigID) and rate-limit are managed
	// explicitly by callers. A cascading Save would otherwise clobber their usage counters.
	if err := txDB.WithContext(ctx).Omit(clause.Associations).Save(modelConfig).Error; err != nil {
		return s.parseGormError(err)
	}
	return nil
}

// UpdateModelConfigs updates multiple model configs in the database.
func (s *RDBConfigStore) UpdateModelConfigs(ctx context.Context, modelConfigs []*tables.TableModelConfig, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.UpdateModelConfigs(ctx, modelConfigs, transaction)
		})
	}

	txDB := tx[0]
	sortedModelConfigs := append([]*tables.TableModelConfig(nil), modelConfigs...)
	sort.Slice(sortedModelConfigs, func(i, j int) bool { return sortedModelConfigs[i].ID < sortedModelConfigs[j].ID })
	for _, mc := range sortedModelConfigs {
		if err := s.UpdateModelConfig(ctx, mc, txDB); err != nil {
			return err
		}
	}
	return nil
}

// DeleteModelConfig deletes a model config from the database.
func (s *RDBConfigStore) DeleteModelConfig(ctx context.Context, id string, tx ...*gorm.DB) error {
	if len(tx) == 0 || tx[0] == nil {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.DeleteModelConfig(ctx, id, transaction)
		})
	}

	txDB := tx[0]
	// Fetch the model config with its owned budgets to collect all IDs to clean up.
	var modelConfig tables.TableModelConfig
	if err := dbForUpdate(txDB.WithContext(ctx)).Preload("Budgets").First(&modelConfig, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Collect budget IDs from both the Budgets slice (active path, owned via ModelConfigID)
	// and the legacy single BudgetID column.
	budgetIDs := make([]string, 0, len(modelConfig.Budgets)+1)
	for i := range modelConfig.Budgets {
		budgetIDs = append(budgetIDs, modelConfig.Budgets[i].ID)
	}
	if modelConfig.BudgetID != nil {
		budgetIDs = append(budgetIDs, *modelConfig.BudgetID)
	}
	rateLimitID := modelConfig.RateLimitID
	// Delete the model config first
	if err := txDB.WithContext(ctx).Delete(&tables.TableModelConfig{}, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return s.parseGormError(err)
	}
	// Delete the owned budgets (don't rely on FK cascade — it isn't applied to
	// pre-existing tables on all dialects).
	if len(budgetIDs) > 0 {
		if err := txDB.WithContext(ctx).Delete(&tables.TableBudget{}, "id IN ?", budgetIDs).Error; err != nil {
			return err
		}
	}
	// Delete the rate limit if it exists
	if rateLimitID != nil {
		if err := txDB.WithContext(ctx).Delete(&tables.TableRateLimit{}, "id = ?", *rateLimitID).Error; err != nil {
			return err
		}
	}
	return nil
}

// GetGovernanceConfig retrieves the governance configuration from the database, through tx when one is
// given so a caller can plan writes from the state its own transaction sees.
func (s *RDBConfigStore) GetGovernanceConfig(ctx context.Context, tx ...*gorm.DB) (*GovernanceConfig, error) {
	db := s.DB()
	var txDB *gorm.DB
	if len(tx) > 0 && tx[0] != nil {
		db, txDB = tx[0], tx[0]
	}
	var virtualKeys []tables.TableVirtualKey
	var teams []tables.TableTeam
	var customers []tables.TableCustomer
	var budgets []tables.TableBudget
	var rateLimits []tables.TableRateLimit
	var modelConfigs []tables.TableModelConfig
	var providers []tables.TableProvider
	var routingRules []tables.TableRoutingRule
	var pricingOverrides []tables.TablePricingOverride
	var governanceConfigs []tables.TableGovernanceConfig

	loadedVKs, err := s.getGovernanceConfigVirtualKeys(ctx, txDB)
	if err != nil {
		return nil, err
	}
	virtualKeys = loadedVKs
	if err := db.WithContext(ctx).
		Select(teamSelectWithVKCount).
		Find(&teams).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&customers).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&budgets).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&rateLimits).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&modelConfigs).Error; err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&providers).Error; err != nil {
		return nil, err
	}
	if err := s.loadRoutingRulesOrderedFrom(ctx, txDB, &routingRules); err != nil {
		return nil, err
	}
	if err := db.WithContext(ctx).Find(&pricingOverrides).Error; err != nil {
		return nil, err
	}
	// Fetching governance config for username and password
	if err := db.WithContext(ctx).Find(&governanceConfigs).Error; err != nil {
		return nil, err
	}
	// Check if any config is present
	if len(virtualKeys) == 0 && len(teams) == 0 && len(customers) == 0 && len(budgets) == 0 && len(rateLimits) == 0 && len(modelConfigs) == 0 && len(providers) == 0 && len(governanceConfigs) == 0 && len(routingRules) == 0 && len(pricingOverrides) == 0 {
		return nil, nil
	}
	var authConfig *AuthConfig
	var complexityAnalyzerConfig *ComplexityAnalyzerConfig
	var complexitySemanticConfig *complexitySemanticConfigRecord
	if len(governanceConfigs) > 0 {
		// Checking if username and password is present
		var username *string
		var password *string
		var isEnabled bool
		for _, entry := range governanceConfigs {
			switch entry.Key {
			case tables.ConfigAdminUsernameKey:
				username = bifrost.Ptr(entry.Value)
			case tables.ConfigAdminPasswordKey:
				password = bifrost.Ptr(entry.Value)
			case tables.ConfigIsAuthEnabledKey:
				isEnabled = entry.Value == "true"
			case tables.ConfigComplexityAnalyzerConfigKey:
				if strings.TrimSpace(entry.Value) == "" {
					continue
				}
				decoded, err := DecodeComplexityAnalyzerConfig([]byte(entry.Value))
				if err != nil {
					if s.logger != nil {
						s.logger.Warn("failed to load complexity analyzer config from governance_config: %v", err)
					}
					continue
				}
				complexityAnalyzerConfig = decoded
			case tables.ConfigComplexitySemanticConfigKey:
				if strings.TrimSpace(entry.Value) == "" {
					continue
				}
				decoded, err := decodeComplexitySemanticConfigRow([]byte(entry.Value))
				if err != nil {
					if s.logger != nil {
						s.logger.Warn("failed to load complexity semantic config from governance_config: %v", err)
					}
					continue
				}
				complexitySemanticConfig = decoded
			}
		}
		// Attached after the loop because governance_config rows arrive in no
		// particular order, so the semantic row may be read before the analyzer
		// row it belongs to. A semantic section that fails validation is dropped
		// rather than discarding the analyzer config with it, matching how a
		// bad analyzer row degrades to defaults instead of failing the load.
		// The analyzer row alone is not a usable config: it carries tier
		// boundaries, while the exemplars every classification needs live in the
		// semantic row. Without that row there is nothing to route with, so the
		// caller falls back to defaults exactly as it would on a fresh install.
		if complexityAnalyzerConfig != nil {
			combined := applyComplexitySemanticConfigRow(complexityAnalyzerConfig, complexitySemanticConfig)
			if combined == nil {
				complexityAnalyzerConfig = nil
			} else {
				normalized := combined.Normalized()
				if err := normalized.Validate(); err != nil {
					if s.logger != nil {
						s.logger.Warn("failed to apply complexity semantic config from governance_config: %v", err)
					}
					complexityAnalyzerConfig = nil
				} else {
					complexityAnalyzerConfig = &normalized
				}
			}
		}
		if username != nil && password != nil {
			authConfig = &AuthConfig{
				AdminUserName: schemas.NewSecretVar(*username),
				AdminPassword: schemas.NewSecretVar(*password),
				IsEnabled:     isEnabled,
			}
		}
	}
	return &GovernanceConfig{
		VirtualKeys:              virtualKeys,
		Teams:                    teams,
		Customers:                customers,
		Budgets:                  budgets,
		RateLimits:               rateLimits,
		ModelConfigs:             modelConfigs,
		Providers:                providers,
		RoutingRules:             routingRules,
		PricingOverrides:         pricingOverrides,
		AuthConfig:               authConfig,
		ComplexityAnalyzerConfig: complexityAnalyzerConfig,
	}, nil
}

// GetComplexityAnalyzerConfig retrieves the typed complexity analyzer config.
func (s *RDBConfigStore) GetComplexityAnalyzerConfig(ctx context.Context) (*ComplexityAnalyzerConfig, error) {
	return s.getComplexityAnalyzerConfigWithDB(ctx, s.DB())
}

// getComplexityAnalyzerConfigWithDB reads the analyzer row and the semantic row
// and combines them into one runtime config. Both are required: the analyzer row
// holds the tier boundaries and the semantic row holds the exemplars, and a
// config missing either cannot classify anything.
func (s *RDBConfigStore) getComplexityAnalyzerConfigWithDB(ctx context.Context, db *gorm.DB) (*ComplexityAnalyzerConfig, error) {
	if db == nil {
		db = s.DB()
	}

	var configEntry tables.TableGovernanceConfig
	err := db.WithContext(ctx).First(&configEntry, "key = ?", tables.ConfigComplexityAnalyzerConfigKey).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if strings.TrimSpace(configEntry.Value) == "" {
		return nil, nil
	}
	decoded, err := DecodeComplexityAnalyzerConfig([]byte(configEntry.Value))
	if err != nil {
		return nil, err
	}
	if decoded == nil {
		return nil, nil
	}

	semantic, err := s.getComplexitySemanticConfigWithDB(ctx, db)
	if err != nil {
		return nil, err
	}
	combined := applyComplexitySemanticConfigRow(decoded, semantic)
	if combined == nil {
		// Boundaries without exemplars cannot classify anything. Report it the
		// same way an absent analyzer row is reported, so callers fall back to
		// defaults rather than to a config that would fail validation.
		return nil, nil
	}

	normalized := combined.Normalized()
	if err := normalized.Validate(); err != nil {
		// The rows are present but do not combine into something this version
		// can run. That is an unreadable stored config, not an unreachable
		// store, and callers with defaults should degrade rather than fail.
		return nil, fmt.Errorf("%w: invalid complexity analyzer config: %w", ErrConfigUnreadable, err)
	}
	return &normalized, nil
}

// getComplexitySemanticConfigWithDB reads the semantic row. An absent or empty
// row means semantic classification is not configured, which is not an error.
func (s *RDBConfigStore) getComplexitySemanticConfigWithDB(ctx context.Context, db *gorm.DB) (*complexitySemanticConfigRecord, error) {
	if db == nil {
		db = s.DB()
	}

	var configEntry tables.TableGovernanceConfig
	err := db.WithContext(ctx).First(&configEntry, "key = ?", tables.ConfigComplexitySemanticConfigKey).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if strings.TrimSpace(configEntry.Value) == "" {
		return nil, nil
	}
	return decodeComplexitySemanticConfigRow([]byte(configEntry.Value))
}

// UpdateComplexityAnalyzerConfig normalizes, validates, and persists the typed analyzer config.
func (s *RDBConfigStore) UpdateComplexityAnalyzerConfig(ctx context.Context, config *ComplexityAnalyzerConfig, tx ...*gorm.DB) error {
	if config == nil {
		return fmt.Errorf("complexity analyzer config is nil")
	}

	normalized := config.Normalized()
	if err := normalized.Validate(); err != nil {
		return err
	}

	if len(tx) > 0 && tx[0] != nil {
		return s.updateComplexityAnalyzerConfigWithTx(ctx, &normalized, tx[0], true)
	}
	// Standalone calls own the transaction so the carry-over read below and the save
	// that follows it cannot interleave with a concurrent update.
	return s.DB().WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		return s.updateComplexityAnalyzerConfigWithTx(ctx, &normalized, txDB, true)
	})
}

// ResetComplexityAnalyzerConfig restores the tier boundaries and the phrase lists from
// defaults, invalidates the embedding fingerprint since it named the exemplars just
// replaced, and keeps every other section of the stored record — the semantic block,
// the section hashes — returning what was persisted.
//
// The read and the save share one transaction, and the read takes the same FOR UPDATE lock
// as updateComplexityAnalyzerConfigWithTx, for the same reason that function does: a reset
// that read the record outside the transaction would hold a stale copy of the very sections
// it means to preserve, and would write that stale copy back over an edit committed in
// between. Which sections count as "default" is the caller's to define, so they arrive as an
// argument rather than being rebuilt here.
func (s *RDBConfigStore) ResetComplexityAnalyzerConfig(ctx context.Context, defaults *ComplexityAnalyzerConfig) (*ComplexityAnalyzerConfig, error) {
	if defaults == nil {
		return nil, fmt.Errorf("complexity analyzer defaults are nil")
	}

	var persisted ComplexityAnalyzerConfig
	err := s.DB().WithContext(ctx).Transaction(func(txDB *gorm.DB) error {
		// Lock before reading, so the read is serialized against a concurrent save even
		// when no row exists yet — otherwise a first-time save committed in between is
		// invisible here and gets overwritten by the defaults below.
		if err := s.lockComplexityAnalyzerConfigRow(ctx, txDB); err != nil {
			return err
		}
		existing, err := s.getComplexityAnalyzerConfigWithDB(ctx, dbForUpdate(txDB))
		if err != nil && !errors.Is(err, ErrConfigUnreadable) {
			return err
		}
		// A stored config this version cannot read is the state reset exists to
		// recover from, so it resets to the defaults rather than reporting the
		// error back and leaving the operator with no way out.
		restored := *defaults
		if existing != nil {
			restored = *existing
			restored.TierBoundaries = defaults.TierBoundaries
			restored.Keywords = defaults.Keywords
			// The fingerprint records which exemplars were embedded, and the phrase
			// lists were just replaced, so it is stale.
			restored.EmbeddingFingerprint = ""
		}
		normalized := restored.Normalized()
		if err := normalized.Validate(); err != nil {
			return err
		}
		// carryOverFingerprint is false: an empty fingerprint here means the reset
		// just invalidated it, not that the caller forgot to set it, so the
		// still-stale row on disk must not be read back in to fill it.
		if err := s.updateComplexityAnalyzerConfigWithTx(ctx, &normalized, txDB, false); err != nil {
			return err
		}
		persisted = normalized
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &persisted, nil
}

// lockComplexityAnalyzerConfigRow takes the row lock that serializes the reset and update
// paths against each other, and is what makes that serialization hold on a fresh install.
//
// FOR UPDATE locks a row, so it locks nothing at all when the row does not exist yet: a
// reset and a first-time save would both read "absent" and proceed, letting the reset write
// its defaults over the semantic block the save had just committed — the one section reset
// exists to preserve. Inserting a placeholder first gives both transactions the same row to
// contend for. An empty value still reads back as "no stored config" through
// getComplexityAnalyzerConfigWithDB, so the placeholder changes no caller's view, and the
// caller's own save overwrites it before the transaction commits.
//
// Both rows are locked, always analyzer first, because a save and a reset each
// write both and would otherwise be free to take them in opposite orders.
//
// txDB must be a transaction, otherwise the lock is released before the caller can use it.
func (s *RDBConfigStore) lockComplexityAnalyzerConfigRow(ctx context.Context, txDB *gorm.DB) error {
	for _, key := range []string{
		tables.ConfigComplexityAnalyzerConfigKey,
		tables.ConfigComplexitySemanticConfigKey,
	} {
		if err := txDB.WithContext(ctx).
			Clauses(clause.OnConflict{DoNothing: true}).
			Create(&tables.TableGovernanceConfig{Key: key}).Error; err != nil {
			return err
		}
		var row tables.TableGovernanceConfig
		if err := dbForUpdate(txDB.WithContext(ctx)).
			First(&row, "key = ?", key).Error; err != nil {
			return err
		}
	}
	return nil
}

// readComplexityCarryOverWithDB reads the section hashes and the embedding fingerprint
// off the two stored rows, for a save that arrives without them.
//
// It reads the rows rather than going through getComplexityAnalyzerConfigWithDB, which
// reports "nothing stored" whenever the analyzer row is absent or blank: that is what a
// freshly inserted lock placeholder looks like, and what an installation whose only write
// was the exemplar backfill migration looks like, and in both the semantic row still holds
// the keyword hashes and the fingerprint. An unreadable row is treated as no previous
// state for the same reason: bookkeeping this version cannot decode must not stop a valid
// config from being saved over it.
func (s *RDBConfigStore) readComplexityCarryOverWithDB(ctx context.Context, db *gorm.DB) (ComplexityAnalyzerConfigHashes, string, error) {
	var hashes ComplexityAnalyzerConfigHashes

	// The tier-boundaries hash is the analyzer row's; every other hash, and the
	// fingerprint, belong to the semantic row.
	var analyzerEntry tables.TableGovernanceConfig
	switch err := db.WithContext(ctx).First(&analyzerEntry, "key = ?", tables.ConfigComplexityAnalyzerConfigKey).Error; {
	case err == nil:
		if strings.TrimSpace(analyzerEntry.Value) != "" {
			decoded, err := DecodeComplexityAnalyzerConfig([]byte(analyzerEntry.Value))
			if err != nil && !errors.Is(err, ErrConfigUnreadable) {
				return hashes, "", err
			}
			if decoded != nil {
				hashes.TierBoundaries = decoded.ConfigHashes.TierBoundaries
			}
		}
	case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, ErrNotFound):
	default:
		return hashes, "", err
	}

	semanticRow, err := s.getComplexitySemanticConfigWithDB(ctx, db)
	if err != nil {
		if errors.Is(err, ErrConfigUnreadable) {
			return hashes, "", nil
		}
		return hashes, "", err
	}
	if semanticRow == nil {
		return hashes, "", nil
	}
	hashes.SimpleKeywords = semanticRow.ConfigHashes.SimpleKeywords
	hashes.MediumKeywords = semanticRow.ConfigHashes.MediumKeywords
	hashes.ComplexKeywords = semanticRow.ConfigHashes.ComplexKeywords
	hashes.SemanticSettings = semanticRow.ConfigHashes.SemanticSettings
	hashes.ClassifierSettings = semanticRow.ConfigHashes.ClassifierSettings
	hashes.DecisionSettings = semanticRow.ConfigHashes.DecisionSettings
	hashes.LLMSettings = semanticRow.ConfigHashes.LLMSettings
	hashes.SessionSettings = semanticRow.ConfigHashes.SessionSettings
	hashes.SuggestionsSettings = semanticRow.ConfigHashes.SuggestionsSettings
	return hashes, semanticRow.EmbeddingFingerprint, nil
}

// updateComplexityAnalyzerConfigWithTx carries over ConfigHashes and EmbeddingFingerprint
// from the stored config when the incoming one omits them, then persists the result. The
// row is locked first (a plain read on SQLite, whose writer serialization already prevents
// the interleave) so a concurrent updater cannot save a stale copy of either field between
// this read and the save. txDB must be a transaction.
//
// carryOverFingerprint gates only the fingerprint half of the carry-over: an empty
// ConfigHashes always reads the stored hashes back in, but an empty fingerprint is
// ambiguous between "the caller omitted it" (carry the stored one forward) and "a
// reset just invalidated it" (leave it empty). Callers that intend the latter pass
// false so this does not read the still-stale row it is racing to overwrite.
func (s *RDBConfigStore) updateComplexityAnalyzerConfigWithTx(ctx context.Context, normalized *ComplexityAnalyzerConfig, txDB *gorm.DB, carryOverFingerprint bool) error {
	// Taken unconditionally, not just when the carry-over read below runs: a save that
	// already carries both fields still has to serialize against a concurrent reset.
	if err := s.lockComplexityAnalyzerConfigRow(ctx, txDB); err != nil {
		return err
	}
	needsHashes := normalized.ConfigHashes.Empty()
	needsFingerprint := carryOverFingerprint && normalized.EmbeddingFingerprint == ""
	if needsHashes || needsFingerprint {
		hashes, fingerprint, err := s.readComplexityCarryOverWithDB(ctx, dbForUpdate(txDB))
		if err != nil {
			return err
		}
		if needsHashes {
			normalized.ConfigHashes = hashes
		}
		if needsFingerprint {
			normalized.EmbeddingFingerprint = fingerprint
		}
	}

	raw, err := encodeComplexityAnalyzerConfig(*normalized)
	if err != nil {
		return err
	}
	if err := s.UpdateConfig(ctx, &tables.TableGovernanceConfig{
		Key:   tables.ConfigComplexityAnalyzerConfigKey,
		Value: string(raw),
	}, txDB); err != nil {
		return err
	}

	semanticRaw, err := encodeComplexitySemanticConfigRow(*normalized)
	if err != nil {
		return err
	}
	return s.UpdateConfig(ctx, &tables.TableGovernanceConfig{
		Key:   tables.ConfigComplexitySemanticConfigKey,
		Value: string(semanticRaw),
	}, txDB)
}

// GetAuthConfig retrieves the auth configuration from the database.
func (s *RDBConfigStore) GetAuthConfig(ctx context.Context) (*AuthConfig, error) {
	var username *string
	var password *string
	var isEnabled bool
	if err := s.DB().WithContext(ctx).First(&tables.TableGovernanceConfig{}, "key = ?", tables.ConfigAdminUsernameKey).Select("value").Scan(&username).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	if err := s.DB().WithContext(ctx).First(&tables.TableGovernanceConfig{}, "key = ?", tables.ConfigAdminPasswordKey).Select("value").Scan(&password).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	if err := s.DB().WithContext(ctx).First(&tables.TableGovernanceConfig{}, "key = ?", tables.ConfigIsAuthEnabledKey).Select("value").Scan(&isEnabled).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	if username == nil || password == nil {
		return nil, nil
	}
	return &AuthConfig{
		AdminUserName: schemas.NewSecretVar(*username),
		AdminPassword: schemas.NewSecretVar(*password),
		IsEnabled:     isEnabled,
	}, nil
}

// UpdateAuthConfig updates the auth configuration in the database.
func (s *RDBConfigStore) UpdateAuthConfig(ctx context.Context, config *AuthConfig) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&tables.TableGovernanceConfig{
			Key:   tables.ConfigAdminUsernameKey,
			Value: config.AdminUserName.GetValue(),
		}).Error; err != nil {
			return err
		}
		if err := tx.Save(&tables.TableGovernanceConfig{
			Key:   tables.ConfigAdminPasswordKey,
			Value: config.AdminPassword.GetValue(),
		}).Error; err != nil {
			return err
		}
		if err := tx.Save(&tables.TableGovernanceConfig{
			Key:   tables.ConfigIsAuthEnabledKey,
			Value: fmt.Sprintf("%t", config.IsEnabled),
		}).Error; err != nil {
			return err
		}
		return nil
	})
}

// GetProxyConfig retrieves the proxy configuration from the database.
func (s *RDBConfigStore) GetProxyConfig(ctx context.Context) (*tables.GlobalProxyConfig, error) {
	var configEntry tables.TableGovernanceConfig
	if err := s.DB().WithContext(ctx).First(&configEntry, "key = ?", tables.ConfigProxyKey).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if configEntry.Value == "" {
		return nil, nil
	}
	var proxyConfig tables.GlobalProxyConfig
	if err := json.Unmarshal([]byte(configEntry.Value), &proxyConfig); err != nil {
		return nil, fmt.Errorf("failed to unmarshal proxy config: %w", err)
	}
	// Decrypt the password if it's not empty
	if proxyConfig.Password != "" {
		decryptedPassword, err := encrypt.Decrypt(proxyConfig.Password)
		if err != nil {
			// If decryption fails due to uninitialized key, the password might be stored in plaintext
			// (from before encryption was enabled), so we return it as-is
			if !errors.Is(err, encrypt.ErrEncryptionKeyNotInitialized) {
				return nil, fmt.Errorf("failed to decrypt proxy password: %w", err)
			}
		} else {
			proxyConfig.Password = decryptedPassword
		}
	}
	return &proxyConfig, nil
}

// UpdateProxyConfig updates the proxy configuration in the database.
func (s *RDBConfigStore) UpdateProxyConfig(ctx context.Context, config *tables.GlobalProxyConfig) error {
	// Create a copy to avoid modifying the original config
	configCopy := *config

	// Encrypt the password if it's not empty
	if configCopy.Password != "" {
		encryptedPassword, err := encrypt.Encrypt(configCopy.Password)
		if err != nil {
			return fmt.Errorf("failed to encrypt proxy password: %w", err)
		}
		configCopy.Password = encryptedPassword
	}

	configJSON, err := json.Marshal(&configCopy)
	if err != nil {
		return fmt.Errorf("failed to marshal proxy config: %w", err)
	}
	return s.DB().WithContext(ctx).Save(&tables.TableGovernanceConfig{
		Key:   tables.ConfigProxyKey,
		Value: string(configJSON),
	}).Error
}

// GetRestartRequiredConfig retrieves the restart required configuration from the database.
func (s *RDBConfigStore) GetRestartRequiredConfig(ctx context.Context) (*tables.RestartRequiredConfig, error) {
	var configEntry tables.TableGovernanceConfig
	if err := s.DB().WithContext(ctx).First(&configEntry, "key = ?", tables.ConfigRestartRequiredKey).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if configEntry.Value == "" {
		return nil, nil
	}
	var restartConfig tables.RestartRequiredConfig
	if err := json.Unmarshal([]byte(configEntry.Value), &restartConfig); err != nil {
		return nil, fmt.Errorf("failed to unmarshal restart required config: %w", err)
	}
	return &restartConfig, nil
}

// SetRestartRequiredConfig sets the restart required configuration in the database.
func (s *RDBConfigStore) SetRestartRequiredConfig(ctx context.Context, config *tables.RestartRequiredConfig) error {
	configJSON, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal restart required config: %w", err)
	}
	return s.DB().WithContext(ctx).Save(&tables.TableGovernanceConfig{
		Key:   tables.ConfigRestartRequiredKey,
		Value: string(configJSON),
	}).Error
}

// ClearRestartRequiredConfig clears the restart required configuration in the database.
func (s *RDBConfigStore) ClearRestartRequiredConfig(ctx context.Context) error {
	return s.DB().WithContext(ctx).Save(&tables.TableGovernanceConfig{
		Key:   tables.ConfigRestartRequiredKey,
		Value: `{"required":false,"reason":""}`,
	}).Error
}

// GetSession retrieves a session from the database.
func (s *RDBConfigStore) GetSession(ctx context.Context, token string) (*tables.SessionsTable, error) {
	var session tables.SessionsTable
	tokenHash := encrypt.HashSHA256(token)
	err := s.DB().WithContext(ctx).First(&session, "token_hash = ?", tokenHash).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Fall back to plaintext lookup for rows written before the hash existed. Only rows
			// still stored in plaintext qualify: an encrypted row's token column holds
			// ciphertext, which is not the token and must not resolve the session.
			if err := s.DB().WithContext(ctx).Where(plaintextRowPredicate).First(&session, "token = ?", token).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, nil
				}
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	return &session, nil
}

// CreateSession creates a new session in the database.
func (s *RDBConfigStore) CreateSession(ctx context.Context, session *tables.SessionsTable) error {
	return s.DB().WithContext(ctx).Create(session).Error
}

// DeleteSession deletes a session from the database.
func (s *RDBConfigStore) DeleteSession(ctx context.Context, token string) error {
	tokenHash := encrypt.HashSHA256(token)
	var session tables.SessionsTable
	if err := s.DB().WithContext(ctx).First(&session, "token_hash = ?", tokenHash).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Fall back to plaintext lookup for rows written before the hash existed, and only for
			// rows still stored in plaintext (see GetSession).
			return s.DB().WithContext(ctx).Where(plaintextRowPredicate).Delete(&tables.SessionsTable{}, "token = ?", token).Error
		}
		return err
	}
	result := s.DB().WithContext(ctx).Delete(&session)
	if result.Error != nil {
		return result.Error
	}
	return nil
}

// FlushSessions flushes all sessions from the database.
func (s *RDBConfigStore) FlushSessions(ctx context.Context) error {
	return s.DB().WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&tables.SessionsTable{}).Error
}

// CreateTempToken inserts a new temp_tokens row. The plaintext token must be
// set on the struct; the BeforeSave hook populates token_hash and (when
// encryption is enabled) encrypts the plaintext in place. The optional tx
// lets callers fold this write into an existing transaction (mirrors the
// pattern used by other mutating configstore methods).
func (s *RDBConfigStore) CreateTempToken(ctx context.Context, token *tables.TempToken, tx ...*gorm.DB) error {
	db := s.DB()
	if len(tx) > 0 {
		db = tx[0]
	}
	return db.WithContext(ctx).Create(token).Error
}

// GetTempTokenByHash retrieves a temp_tokens row by the SHA-256 hash of its
// plaintext. Returns (nil, nil) when no row matches — callers should treat that
// as "no such token" rather than an error.
func (s *RDBConfigStore) GetTempTokenByHash(ctx context.Context, tokenHash string) (*tables.TempToken, error) {
	var token tables.TempToken
	err := s.DB().WithContext(ctx).First(&token, "token_hash = ?", tokenHash).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &token, nil
}

// DeleteTempTokensByResourceID hard-deletes every row matching (scope,
// resource_id). Used by lifecycle owners (e.g. OAuth provider on flow
// termination) to invalidate the link as soon as the work it authorized
// completes. The (scope, resource_id) pair — not resource_id alone — keeps
// future scopes that happen to reuse the same opaque ID untouched. The
// optional tx lets callers fold the delete into an existing transaction.
func (s *RDBConfigStore) DeleteTempTokensByResourceID(ctx context.Context, scope, resourceID string, tx ...*gorm.DB) (int64, error) {
	db := s.DB()
	if len(tx) > 0 {
		db = tx[0]
	}
	res := db.WithContext(ctx).
		Where("scope = ? AND resource_id = ?", scope, resourceID).
		Delete(&tables.TempToken{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// DeleteExpiredTempTokens hard-deletes rows whose expires_at is at or before
// the given cutoff. Returns the number of rows deleted.
func (s *RDBConfigStore) DeleteExpiredTempTokens(ctx context.Context, before time.Time) (int64, error) {
	res := s.DB().WithContext(ctx).Where("expires_at <= ?", before).Delete(&tables.TempToken{})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// ExecuteTransaction executes a transaction.
func (s *RDBConfigStore) ExecuteTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return s.DB().WithContext(ctx).Transaction(fn)
}

// RetryOnNotFound retries a function up to 3 times with 1-second delays if it returns ErrNotFound
func (s *RDBConfigStore) RetryOnNotFound(ctx context.Context, fn func(ctx context.Context) (any, error), maxRetries int, retryDelay time.Duration) (any, error) {
	var lastErr error
	for attempt := range maxRetries {
		result, err := fn(ctx)
		if err == nil {
			return result, nil
		}
		if !errors.Is(err, ErrNotFound) && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}

		lastErr = err

		// Don't wait after the last attempt
		if attempt < maxRetries-1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDelay):
				// Continue to next retry
			}
		}
	}
	return nil, lastErr
}

// doesTableExist checks if a table exists in the database.
func (s *RDBConfigStore) doesTableExist(ctx context.Context, tableName string) bool {
	return s.DB().WithContext(ctx).Migrator().HasTable(tableName)
}

func (s *RDBConfigStore) doesColumnExist(ctx context.Context, tableName, columnName string) bool {
	return s.DB().WithContext(ctx).Migrator().HasColumn(tableName, columnName)
}

// removeNullKeys removes null keys from the database.
func (s *RDBConfigStore) removeNullKeys(ctx context.Context) error {
	return s.DB().WithContext(ctx).Exec("DELETE FROM config_keys WHERE key_id IS NULL OR value IS NULL").Error
}

// removeDuplicateKeysAndNullKeys removes duplicate keys based on key_id and value combination
// Keeps the record with the smallest ID (oldest record) and deletes duplicates
func (s *RDBConfigStore) removeDuplicateKeysAndNullKeys(ctx context.Context) error {
	s.logger.Debug("removing duplicate keys and null keys from the database")
	// Check if the config_keys table exists first
	if !s.doesTableExist(ctx, "config_keys") {
		return nil
	}
	s.logger.Debug("removing null keys from the database")
	// First, remove null keys
	if err := s.removeNullKeys(ctx); err != nil {
		return fmt.Errorf("failed to remove null keys: %w", err)
	}
	s.logger.Debug("deleting duplicate keys from the database")
	// Find and delete duplicate keys, keeping only the one with the smallest ID
	// This query deletes all records except the one with the minimum ID for each (key_id, value) pair
	result := s.DB().WithContext(ctx).Exec(`
		DELETE FROM config_keys
		WHERE id NOT IN (
			SELECT MIN(id)
			FROM config_keys
			GROUP BY key_id, value
		)
	`)

	if result.Error != nil {
		return fmt.Errorf("failed to remove duplicate keys: %w", result.Error)
	}
	s.logger.Debug("migration complete")
	return nil
}

// Close closes the SQLite config store.
func (s *RDBConfigStore) Close(ctx context.Context) error {
	sqlDB, err := s.DB().DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// TryAcquireLock attempts to insert a lock row. Returns true if the lock was acquired.
// Uses INSERT ... ON CONFLICT DO NOTHING for atomic lock acquisition.
func (s *RDBConfigStore) TryAcquireLock(ctx context.Context, lock *tables.TableDistributedLock) (bool, error) {
	// Set CreatedAt if not already set
	if lock.CreatedAt.IsZero() {
		lock.CreatedAt = time.Now().UTC()
	}

	// Use GORM clause-based insert for dialect-appropriate SQL
	result := s.DB().WithContext(ctx).Clauses(
		clause.OnConflict{
			Columns:   []clause.Column{{Name: "lock_key"}},
			DoNothing: true,
		},
	).Create(lock)

	if result.Error != nil {
		return false, fmt.Errorf("failed to acquire lock: %w", result.Error)
	}

	// If RowsAffected is 1, the lock was acquired
	return result.RowsAffected == 1, nil
}

// GetLock retrieves a lock by its key. Returns nil if the lock doesn't exist.
func (s *RDBConfigStore) GetLock(ctx context.Context, lockKey string) (*tables.TableDistributedLock, error) {
	var lock tables.TableDistributedLock
	result := s.DB().WithContext(ctx).Where("lock_key = ?", lockKey).First(&lock)

	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get lock: %w", result.Error)
	}

	return &lock, nil
}

// UpdateLockExpiry updates the expiration time for an existing lock.
// Only succeeds if the holder ID matches the current lock holder.
func (s *RDBConfigStore) UpdateLockExpiry(ctx context.Context, lockKey, holderID string, expiresAt time.Time) error {
	result := s.DB().WithContext(ctx).Model(&tables.TableDistributedLock{}).
		Where("lock_key = ? AND holder_id = ? AND expires_at > ?", lockKey, holderID, time.Now().UTC()).
		Update("expires_at", expiresAt)

	if result.Error != nil {
		return fmt.Errorf("failed to update lock expiry: %w", result.Error)
	}

	if result.RowsAffected == 0 {
		return ErrLockNotHeld
	}

	return nil
}

// ReleaseLock deletes a lock if the holder ID matches.
// Returns true if the lock was released, false if it wasn't held by the given holder.
func (s *RDBConfigStore) ReleaseLock(ctx context.Context, lockKey, holderID string) (bool, error) {
	result := s.DB().WithContext(ctx).
		Where("lock_key = ? AND holder_id = ?", lockKey, holderID).
		Delete(&tables.TableDistributedLock{})

	if result.Error != nil {
		return false, fmt.Errorf("failed to release lock: %w", result.Error)
	}

	return result.RowsAffected > 0, nil
}

// CleanupExpiredLocks removes all locks that have expired.
// Returns the number of locks cleaned up.
func (s *RDBConfigStore) CleanupExpiredLocks(ctx context.Context) (int64, error) {
	result := s.DB().WithContext(ctx).
		Where("expires_at < ?", time.Now().UTC()).
		Delete(&tables.TableDistributedLock{})

	if result.Error != nil {
		return 0, fmt.Errorf("failed to cleanup expired locks: %w", result.Error)
	}

	return result.RowsAffected, nil
}

// CleanupExpiredLockByKey atomically deletes a specific lock only if it has expired.
// Returns true if an expired lock was deleted, false if the lock doesn't exist or hasn't expired.
func (s *RDBConfigStore) CleanupExpiredLockByKey(ctx context.Context, lockKey string) (bool, error) {
	result := s.DB().WithContext(ctx).
		Where("lock_key = ? AND expires_at < ?", lockKey, time.Now().UTC()).
		Delete(&tables.TableDistributedLock{})

	if result.Error != nil {
		return false, fmt.Errorf("failed to cleanup expired lock: %w", result.Error)
	}

	return result.RowsAffected > 0, nil
}

// ==================== OAuth Methods ====================

// GetOauthConfigByID retrieves an OAuth config by its ID
func (s *RDBConfigStore) GetOauthConfigByID(ctx context.Context, id string) (*tables.TableOauthConfig, error) {
	var config tables.TableOauthConfig
	result := s.DB().WithContext(ctx).Where("id = ?", id).First(&config)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth config: %w", result.Error)
	}
	return &config, nil
}

// GetOauthConfigsByIDs retrieves multiple OAuth configs by their IDs in a single query.
// Returns a map keyed by config ID for O(1) lookup.
func (s *RDBConfigStore) GetOauthConfigsByIDs(ctx context.Context, ids []string) (map[string]*tables.TableOauthConfig, error) {
	if len(ids) == 0 {
		return map[string]*tables.TableOauthConfig{}, nil
	}
	var configs []tables.TableOauthConfig
	if err := s.DB().WithContext(ctx).Where("id IN ?", ids).Find(&configs).Error; err != nil {
		return nil, fmt.Errorf("failed to batch-get oauth configs: %w", err)
	}
	result := make(map[string]*tables.TableOauthConfig, len(configs))
	for i := range configs {
		result[configs[i].ID] = &configs[i]
	}
	return result, nil
}

// GetOauthTokenByID retrieves an OAuth token by its ID
func (s *RDBConfigStore) GetOauthTokenByID(ctx context.Context, id string) (*tables.TableMCPOauthToken, error) {
	var token tables.TableMCPOauthToken
	result := s.DB().WithContext(ctx).Where("id = ?", id).First(&token)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth token: %w", result.Error)
	}
	return &token, nil
}

// GetSharedOauthTokenByConfigID resolves the single shared-mode token row for
// a config — the replacement for the retired TableOauthConfig.TokenID FK
// shortcut. Not filtered by status: RevokeToken needs to reach a
// 'needs_reauth' row too, to delete it; GetAccessToken (the one caller that
// only wants a usable credential) checks token.Status itself after the load.
func (s *RDBConfigStore) GetSharedOauthTokenByConfigID(ctx context.Context, oauthConfigID string) (*tables.TableMCPOauthToken, error) {
	if oauthConfigID == "" {
		return nil, nil
	}
	var token tables.TableMCPOauthToken
	// Nothing in the schema guarantees at most one auth_mode='shared' row per
	// oauth_config_id (idx_mcp_oauth_tokens_shared_mcp is unique on
	// mcp_client_id only, and explicitly excludes rows where mcp_client_id =
	// '' — exactly the shape a stale/orphaned row can carry). Prefer an
	// active row, then the most recently updated, so a stale row left behind
	// by an earlier bug or a partial cleanup can't shadow the live one.
	result := s.DB().WithContext(ctx).
		Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "shared").
		Order("CASE WHEN status = 'active' THEN 0 ELSE 1 END, updated_at DESC, id DESC").
		First(&token)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get shared oauth token by config id: %w", result.Error)
	}
	return &token, nil
}

// DeleteSharedOauthTokensByConfigID deletes every auth_mode='shared' token
// row for oauthConfigID. Used both by RevokeToken (so revocation can't leave
// a duplicate shared row usable — see GetSharedOauthTokenByConfigID's doc
// comment) and by CompleteOAuthFlow's shared-token branch (so re-running the
// shared OAuth flow for an already-authorized config, e.g. via the
// reauthorize endpoint, can't accumulate a second row in the first place).
func (s *RDBConfigStore) DeleteSharedOauthTokensByConfigID(ctx context.Context, oauthConfigID string, tx ...*gorm.DB) error {
	if oauthConfigID == "" {
		return nil
	}
	db := s.DB()
	if len(tx) > 0 {
		db = tx[0]
	}
	result := db.WithContext(ctx).
		Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "shared").
		Delete(&tables.TableMCPOauthToken{})
	if result.Error != nil {
		return fmt.Errorf("failed to delete shared oauth tokens by config id: %w", result.Error)
	}
	return nil
}

// GetSharedOauthTokensByConfigIDs is GetSharedOauthTokenByConfigID's batch
// counterpart: resolves the auth_mode='shared' token row for each of the
// given oauth config IDs in one query, keyed by OauthConfigID. Applies the
// same active-first, most-recently-updated ordering, so a stale duplicate
// row can't shadow the live one. Not filtered by status; configs with no
// shared row are absent from the map.
func (s *RDBConfigStore) GetSharedOauthTokensByConfigIDs(ctx context.Context, oauthConfigIDs []string) (map[string]*tables.TableMCPOauthToken, error) {
	if len(oauthConfigIDs) == 0 {
		return map[string]*tables.TableMCPOauthToken{}, nil
	}
	var tokens []tables.TableMCPOauthToken
	if err := s.DB().WithContext(ctx).
		Where("oauth_config_id IN ? AND auth_mode = ?", oauthConfigIDs, "shared").
		Order("CASE WHEN status = 'active' THEN 0 ELSE 1 END, updated_at DESC, id DESC").
		Find(&tokens).Error; err != nil {
		return nil, fmt.Errorf("failed to batch-get shared oauth tokens: %w", err)
	}
	// The ordering above puts the preferred row for each config first, so the
	// first write per key wins and later duplicates are dropped.
	result := make(map[string]*tables.TableMCPOauthToken, len(tokens))
	for i := range tokens {
		if _, seen := result[tokens[i].OauthConfigID]; seen {
			continue
		}
		result[tokens[i].OauthConfigID] = &tokens[i]
	}
	return result, nil
}

// GetAdminOauthTokenByMCPClientID resolves the single retained admin-mode
// token row for an MCP client — the bootstrap-verification credential kept
// alive for a per-user client's periodic tool-discovery refresh (see
// GetSharedOauthTokenByConfigID's doc comment for the parallel shared-mode
// case). Keyed by mcp_client_id because every admin row carries it — set at
// promotion for per_user_oauth, at bootstrap for token_exchange (whose rows
// have no oauth_configs template at all). Not filtered by status: callers
// inspect token.Status themselves. Returns (nil, nil) when no admin token
// exists for this client.
func (s *RDBConfigStore) GetAdminOauthTokenByMCPClientID(ctx context.Context, mcpClientID string) (*tables.TableMCPOauthToken, error) {
	if mcpClientID == "" {
		return nil, nil
	}
	var token tables.TableMCPOauthToken
	result := s.DB().WithContext(ctx).Where("mcp_client_id = ? AND auth_mode = ?", mcpClientID, "admin").First(&token)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get admin oauth token by mcp client id: %w", result.Error)
	}
	return &token, nil
}

// GetLastSignedInOauthUserTokens returns up to limit active per-identity token
// rows of an MCP client, most recent sign-in first. Rows from before
// signed_in_at existed order by created_at.
func (s *RDBConfigStore) GetLastSignedInOauthUserTokens(ctx context.Context, mcpClientID string, limit int) ([]tables.TableMCPOauthToken, error) {
	if mcpClientID == "" || limit <= 0 {
		return nil, nil
	}
	var tokens []tables.TableMCPOauthToken
	if err := s.DB().WithContext(ctx).
		Where("mcp_client_id = ? AND auth_mode IN ? AND status = ?", mcpClientID, perUserOauthAuthModes, "active").
		Order("COALESCE(signed_in_at, created_at) DESC, id DESC").
		Limit(limit).
		Find(&tokens).Error; err != nil {
		return nil, fmt.Errorf("failed to get last signed-in oauth user tokens: %w", err)
	}
	return tokens, nil
}

// SetOauthStandInToken records tokenID as the caller sign-in standing in for
// the MCP client's dead admin credential, and clears the mark from the client's
// other rows. An empty tokenID clears it from all of them.
func (s *RDBConfigStore) SetOauthStandInToken(ctx context.Context, mcpClientID, tokenID string, at time.Time) error {
	if mcpClientID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// UpdateColumn: a stand-in mark is not an edit of the credential, so updated_at stays.
		if err := tx.Model(&tables.TableMCPOauthToken{}).
			Where("mcp_client_id = ? AND id <> ? AND stood_in_at IS NOT NULL", mcpClientID, tokenID).
			UpdateColumn("stood_in_at", nil).Error; err != nil {
			return fmt.Errorf("failed to clear the oauth stand-in token: %w", err)
		}
		if tokenID == "" {
			return nil
		}
		if err := tx.Model(&tables.TableMCPOauthToken{}).
			Where("mcp_client_id = ? AND id = ?", mcpClientID, tokenID).
			UpdateColumn("stood_in_at", at).Error; err != nil {
			return fmt.Errorf("failed to record the oauth stand-in token: %w", err)
		}
		return nil
	})
}

// GetOauthStandInTokensByMCPClientIDs returns, for each of the given MCP
// clients that has one, the active caller token row recorded as standing in
// for its admin credential, with its virtual key preloaded for display.
func (s *RDBConfigStore) GetOauthStandInTokensByMCPClientIDs(ctx context.Context, mcpClientIDs []string) (map[string]*tables.TableMCPOauthToken, error) {
	result := make(map[string]*tables.TableMCPOauthToken, len(mcpClientIDs))
	if len(mcpClientIDs) == 0 {
		return result, nil
	}
	var tokens []tables.TableMCPOauthToken
	if err := s.DB().WithContext(ctx).Preload("VirtualKey").
		Where("mcp_client_id IN ? AND auth_mode IN ? AND status = ? AND stood_in_at IS NOT NULL", mcpClientIDs, perUserOauthAuthModes, "active").
		Order("stood_in_at ASC").
		Find(&tokens).Error; err != nil {
		return nil, fmt.Errorf("failed to get oauth stand-in tokens: %w", err)
	}
	// Ascending, so the latest mark wins should two rows of a client carry one.
	for i := range tokens {
		result[tokens[i].MCPClientID] = &tokens[i]
	}
	return result, nil
}

// GetAdminOauthTokensByMCPClientIDs is GetAdminOauthTokenByMCPClientID's
// batch counterpart, styled after GetOauthConfigsByIDs: one query resolving
// the retained admin-mode token row for each of the given MCP client IDs,
// keyed by MCPClientID. Not filtered by status: callers inspect token.Status
// themselves (the registry list projects 'needs_reauth' rows into a
// response-only state). Clients with no admin row are simply absent from the
// map. Empty input returns an empty map without querying.
func (s *RDBConfigStore) GetAdminOauthTokensByMCPClientIDs(ctx context.Context, mcpClientIDs []string) (map[string]*tables.TableMCPOauthToken, error) {
	if len(mcpClientIDs) == 0 {
		return map[string]*tables.TableMCPOauthToken{}, nil
	}
	var tokens []tables.TableMCPOauthToken
	if err := s.DB().WithContext(ctx).
		Where("mcp_client_id IN ? AND auth_mode = ?", mcpClientIDs, "admin").
		Find(&tokens).Error; err != nil {
		return nil, fmt.Errorf("failed to batch-get admin oauth tokens: %w", err)
	}
	result := make(map[string]*tables.TableMCPOauthToken, len(tokens))
	for i := range tokens {
		result[tokens[i].MCPClientID] = &tokens[i]
	}
	return result, nil
}

// PromoteSharedOauthTokenToAdmin transactionally installs the shared-mode
// bootstrap token for oauthConfigID as the retained admin-mode discovery
// credential of mcpClientID. Two shapes, both leaving exactly one admin row
// and zero shared rows for the config:
//   - an admin row already exists (a repair flow replacing a dead
//     credential): the fresh shared row's credential fields are copied onto
//     the existing admin row (preserving its ID and CreatedAt, since the row
//     represents the binding) and the shared row is deleted;
//   - no admin row exists (first-time bootstrap): the shared row itself is
//     retagged to auth_mode='admin' with MCPClientID set.
//
// Errors if the shared row is missing or not status='active', since the caller
// must have just completed a successful admin flow, which always leaves an
// active shared row behind (CompleteOAuthFlow's default write). On a per-user
// client that 'shared' row is only ever this transient staging state, never a
// production credential; this promotion (or a revoke on verification failure)
// is what resolves it, so outside that window per-user clients hold no
// shared rows.
func (s *RDBConfigStore) PromoteSharedOauthTokenToAdmin(ctx context.Context, oauthConfigID, mcpClientID string) error {
	if oauthConfigID == "" || mcpClientID == "" {
		return fmt.Errorf("promote shared oauth token to admin: oauthConfigID and mcpClientID are required")
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var shared tables.TableMCPOauthToken
		// Same active-first, most-recently-updated ordering as
		// GetSharedOauthTokenByConfigID: nothing guarantees at most one
		// auth_mode='shared' row per oauth_config_id, and a bare First()
		// without ORDER BY can select a stale row, fail the active-status
		// check below, and reject a repair whose fresh token is actually
		// present.
		if err := dbForUpdate(tx).
			Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "shared").
			Order("CASE WHEN status = 'active' THEN 0 ELSE 1 END, updated_at DESC, id DESC").
			First(&shared).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("no shared oauth token found for config %s to promote", oauthConfigID)
			}
			return fmt.Errorf("failed to load shared oauth token for config %s: %w", oauthConfigID, err)
		}
		if shared.Status != "active" {
			return fmt.Errorf("shared oauth token for config %s has status %q, expected 'active'", oauthConfigID, shared.Status)
		}
		// A fresh admin credential ends any caller sign-in's stand-in for it.
		if err := tx.Model(&tables.TableMCPOauthToken{}).
			Where("mcp_client_id = ? AND stood_in_at IS NOT NULL", mcpClientID).
			UpdateColumn("stood_in_at", nil).Error; err != nil {
			return fmt.Errorf("failed to clear the oauth stand-in token for MCP client %s: %w", mcpClientID, err)
		}

		var admin tables.TableMCPOauthToken
		adminErr := dbForUpdate(tx).
			Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "admin").
			First(&admin).Error
		now := time.Now()
		if adminErr == nil {
			// Replace the existing admin row's credential in place, keeping
			// its identity (ID + CreatedAt: the row represents the binding,
			// not the individual credential), then drop the now-redundant
			// shared row.
			admin.MCPClientID = mcpClientID
			admin.AccessToken = shared.AccessToken
			admin.RefreshToken = shared.RefreshToken
			admin.TokenType = shared.TokenType
			admin.ExpiresAt = shared.ExpiresAt
			admin.Scopes = shared.Scopes
			admin.EncryptionStatus = shared.EncryptionStatus
			admin.Status = "active"
			admin.StatusReason = ""
			admin.LastRefreshedAt = &now
			if err := tx.Save(&admin).Error; err != nil {
				return fmt.Errorf("failed to update admin oauth token for config %s: %w", oauthConfigID, err)
			}
			// Delete every remaining shared row for this config, not just
			// the one selected above: any other shared row left behind
			// (e.g. by a stale/orphaned row predating this promotion) would
			// let GetSharedOauthTokenByConfigID keep returning a shared
			// row, making completeMCPClientOAuth's replay guard read this
			// as a new repair flow instead of a completed one.
			if err := tx.Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "shared").
				Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
				return fmt.Errorf("failed to delete promoted shared oauth token for config %s: %w", oauthConfigID, err)
			}
			return nil
		}
		if !errors.Is(adminErr, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to load admin oauth token for config %s: %w", oauthConfigID, adminErr)
		}

		// First-time promotion: retag the shared row itself.
		shared.AuthMode = "admin"
		shared.MCPClientID = mcpClientID
		if err := tx.Save(&shared).Error; err != nil {
			return fmt.Errorf("failed to retag shared oauth token to admin for config %s: %w", oauthConfigID, err)
		}
		// Same reasoning as the replace-admin-row branch above: clear any
		// other leftover shared row for this config so the replay guard
		// sees the promotion as complete.
		if err := tx.Where("oauth_config_id = ? AND auth_mode = ?", oauthConfigID, "shared").
			Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
			return fmt.Errorf("failed to delete leftover shared oauth tokens for config %s: %w", oauthConfigID, err)
		}
		return nil
	})
}

// CreateOauthConfig creates a new OAuth config
func (s *RDBConfigStore) CreateOauthConfig(ctx context.Context, config *tables.TableOauthConfig) error {
	result := s.DB().WithContext(ctx).Create(config)
	if result.Error != nil {
		return fmt.Errorf("failed to create oauth config: %w", result.Error)
	}
	return nil
}

// CreateOauthToken creates or replaces an MCP OAuth token row, any auth_mode
// alike (shared/user/vk/session/admin). Upserts by looking up any existing
// row for the same binding and reusing its ID, mirroring reconcileVKDirectTokensDB's
// row-locked read-then-write discipline against the same table:
//   - shared: (auth_mode='shared', mcp_client_id) — matches the
//     idx_mcp_oauth_tokens_shared_mcp partial unique index. A shared row with
//     no mcp_client_id yet (still-linking bootstrap) always inserts fresh —
//     that empty-mcp_client_id case is deliberately excluded from the index
//     too, so multiple such rows can coexist without a collision.
//   - per-identity: (auth_mode, identity_column, mcp_client_id) — matches
//     idx_mcp_oauth_tokens_{user,vk,session}_mcp.
//
// Was two separate methods (a plain-insert CreateOauthToken for the shared
// flow, an upserting CreateOauthUserToken for per-identity) until the shared
// flow gained its own upsert need: reauthorizing an already-authorized
// shared client must update its existing token row, not insert a duplicate
// that would violate the partial unique index above.
//
// SELECT + CREATE/UPDATE must be atomic under concurrent same-binding races,
// so this always runs inside a transaction: its own (opened here) when
// called standalone, or the caller-supplied tx when it needs to participate
// in a larger atomic operation — same tx ...*gorm.DB convention as
// DeleteVirtualKeyMCPConfig.
func (s *RDBConfigStore) CreateOauthToken(ctx context.Context, token *tables.TableMCPOauthToken, tx ...*gorm.DB) error {
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.CreateOauthToken(ctx, token, transaction)
		})
	}
	txDB := tx[0]

	var existing tables.TableMCPOauthToken
	var lookupErr error
	switch {
	case token.AuthMode == "shared" && token.MCPClientID != "":
		lookupErr = dbForUpdate(txDB).
			Where("auth_mode = ? AND mcp_client_id = ?", "shared", token.MCPClientID).
			First(&existing).Error
	case token.AuthMode == "admin" && token.MCPClientID != "":
		// Admin rows written directly (token_exchange bootstrap; the
		// per_user_oauth admin row is installed via
		// PromoteSharedOauthTokenToAdmin instead): one per MCP client
		// (idx_mcp_oauth_tokens_admin_mcp), so a second admin write for
		// the same client must reuse this row rather than falling
		// through to Create and violating that unique index.
		lookupErr = dbForUpdate(txDB).
			Where("auth_mode = ? AND mcp_client_id = ?", "admin", token.MCPClientID).
			First(&existing).Error
	case token.UserID != nil && *token.UserID != "":
		lookupErr = dbForUpdate(txDB).
			Where("auth_mode = ? AND user_id = ? AND mcp_client_id = ?", token.AuthMode, *token.UserID, token.MCPClientID).
			First(&existing).Error
	case token.VirtualKeyID != nil && *token.VirtualKeyID != "":
		lookupErr = dbForUpdate(txDB).
			Where("auth_mode = ? AND virtual_key_id = ? AND mcp_client_id = ?", token.AuthMode, *token.VirtualKeyID, token.MCPClientID).
			First(&existing).Error
	case token.SessionID != "":
		lookupErr = dbForUpdate(txDB).
			Where("auth_mode = ? AND session_id = ? AND mcp_client_id = ?", token.AuthMode, token.SessionID, token.MCPClientID).
			First(&existing).Error
	default:
		lookupErr = gorm.ErrRecordNotFound
	}

	if lookupErr == nil {
		token.ID = existing.ID // reuse the row so the unique index sees an UPDATE, not INSERT
		// Preserve the original binding's creation time; the row
		// represents the binding, not the individual credential, so a
		// re-auth shouldn't move CreatedAt forward.
		token.CreatedAt = existing.CreatedAt
		// Stamp LastRefreshedAt so the dashboard surfaces "refreshed Xm
		// ago" after a successful re-auth (this path is only hit on
		// upsert, which always means new credentials replacing old).
		now := time.Now()
		token.LastRefreshedAt = &now
		token.SignedInAt = &now
		token.StoodInAt = existing.StoodInAt // a new sign-in on the binding keeps its stand-in mark
		return txDB.Save(token).Error
	}
	if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to query oauth token: %w", lookupErr)
	}

	if token.SignedInAt == nil {
		now := time.Now()
		token.SignedInAt = &now
	}
	if err := txDB.Create(token).Error; err != nil {
		return fmt.Errorf("failed to create oauth token: %w", err)
	}
	return nil
}

// UpdateOauthConfig updates an existing OAuth config
func (s *RDBConfigStore) UpdateOauthConfig(ctx context.Context, config *tables.TableOauthConfig, tx ...*gorm.DB) error {
	var txDB *gorm.DB
	if len(tx) > 0 {
		txDB = tx[0]
	} else {
		txDB = s.DB()
	}
	result := txDB.WithContext(ctx).Save(config)
	if result.Error != nil {
		return fmt.Errorf("failed to update oauth config: %w", result.Error)
	}
	return nil
}

// UpdateOauthToken updates an existing OAuth token
func (s *RDBConfigStore) UpdateOauthToken(ctx context.Context, token *tables.TableMCPOauthToken) error {
	result := s.DB().WithContext(ctx).Save(token)
	if result.Error != nil {
		return fmt.Errorf("failed to update oauth token: %w", result.Error)
	}
	return nil
}

// RefreshOauthTokenFieldsIfActive persists a successful refresh's new
// credential fields, but only while the row is still 'active' AND its
// stored refresh_token still equals expectedPriorRefreshToken at write time.
// Reads the row FOR UPDATE (a Postgres row lock; a no-op on SQLite, see
// dbForUpdate) inside a transaction so both checks and the write are atomic
// with respect to two distinct concurrent-write hazards:
//   - A RotateMCPOAuthConfig cascade flipping the same row to 'needs_reauth'
//     while this refresh's network round-trip was in flight — without the
//     status check, a plain full-row Save keyed only on ID could silently
//     overwrite that flip back to 'active'.
//   - A second, concurrent refresh of this same row (typically from another
//     cluster node — nothing upstream of this call prevents two nodes from
//     independently redeeming the same refresh_token against the IdP at
//     once) that already won the race and wrote its own newer credentials.
//     The row lock alone does not prevent this: both writers' status checks
//     would still pass since the row is 'active' the whole time, so without
//     comparing refresh_token, the second writer to reach this transaction
//     would simply overwrite the first writer's fresher credentials with
//     its own now-stale ones. Comparing against expectedPriorRefreshToken
//     (the value the caller redeemed upstream, read before the network
//     call) makes this a compare-and-swap: only the writer whose redeemed
//     token is still the row's current one gets to commit.
//
// Loads through the model (not a raw column UPDATE) so BeforeSave's
// encryption hook still runs exactly as it does for every other token write.
func (s *RDBConfigStore) RefreshOauthTokenFieldsIfActive(ctx context.Context, id string, expectedPriorRefreshToken, accessToken, refreshToken string, expiresAt *time.Time, lastRefreshedAt time.Time) (bool, error) {
	updated := false
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current tables.TableMCPOauthToken
		if err := dbForUpdate(tx).Where("id = ?", id).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if current.Status != "active" {
			return nil
		}
		if current.RefreshToken != expectedPriorRefreshToken {
			// Someone else already advanced this row past the refresh_token
			// this call redeemed upstream — this refresh lost the race.
			return nil
		}
		current.AccessToken = accessToken
		current.RefreshToken = refreshToken
		current.ExpiresAt = expiresAt
		current.LastRefreshedAt = &lastRefreshedAt
		if err := tx.Save(&current).Error; err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("failed to refresh oauth token fields: %w", err)
	}
	return updated, nil
}

// DeleteOauthToken deletes an OAuth token by its ID
func (s *RDBConfigStore) DeleteOauthToken(ctx context.Context, id string) error {
	var existing tables.TableMCPOauthToken
	// Check if the token exists before attempting to delete
	err := s.DB().WithContext(ctx).Where("id = ?", id).First(&existing).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // Token doesn't exist, consider it deleted
		}
		return fmt.Errorf("failed to check existence of oauth token: %w", err)
	}
	result := s.DB().WithContext(ctx).Delete(&existing)
	if result.Error != nil {
		return fmt.Errorf("failed to delete oauth token: %w", result.Error)
	}
	return nil
}

// GetExpiringOauthTokens retrieves tokens that are expiring before the given
// time, restricted to the given AuthModes.
func (s *RDBConfigStore) GetExpiringOauthTokens(ctx context.Context, before time.Time, authModes []string) ([]*tables.TableMCPOauthToken, error) {
	if len(authModes) == 0 {
		return nil, nil
	}
	var tokens []*tables.TableMCPOauthToken
	// Only select tokens whose own status is 'active' — a token already
	// flagged 'needs_reauth' (a prior refresh attempt was permanently
	// rejected, e.g. invalid_grant / 401) stays dead until a human
	// re-authorizes it. Without this, the refresh worker would re-select a
	// confirmed-dead token on every tick and log the same failure
	// indefinitely.
	//
	// Refresh is also limited to tokens whose oauth_config is referenced by
	// at least one enabled MCP client: nothing consumes a token while every
	// client using it is disabled (or gone), so background refresh would keep
	// calling the identity provider forever for an unused connection. When a
	// client is re-enabled or attached later, GetAccessToken refreshes inline
	// on first use.
	result := s.DB().WithContext(ctx).
		// mcp_oauth_tokens holds both shared and per-user rows; callers
		// decide which holder types get proactive background refresh via
		// authModes (OAuthTokenRefreshWorker.AuthModes, shared + admin by default).
		Where("auth_mode IN ?", authModes).
		Where("status = ?", "active").
		Where("expires_at IS NOT NULL AND expires_at < ?", before).
		// Two liveness shapes: rows linked through an oauth_configs template
		// (shared / per_user_oauth), and rows bound directly to an MCP
		// client with no template (token_exchange admin credentials, whose
		// oauth_config_id is empty).
		Where("EXISTS (?) OR (mcp_oauth_tokens.oauth_config_id = '' AND EXISTS (?))",
			s.DB().Model(&tables.TableMCPClient{}).
				Select("1").
				Joins("JOIN oauth_configs ON oauth_configs.id = config_mcp_clients.oauth_config_id").
				Where("oauth_configs.id = mcp_oauth_tokens.oauth_config_id AND config_mcp_clients.disabled = ?", false),
			s.DB().Model(&tables.TableMCPClient{}).
				Select("1").
				Where("config_mcp_clients.client_id = mcp_oauth_tokens.mcp_client_id AND config_mcp_clients.disabled = ?", false)).
		Find(&tokens)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get expiring tokens: %w", result.Error)
	}
	return tokens, nil
}

// ---------- OAuth Flow CRUD (mcp_oauth_flows) ----------

// perUserOauthFlowModes is the set of TableMCPOauthFlow.FlowMode values that
// identify a per-identity flow row, as opposed to the admin flow_mode='admin'
// row an MCP client's shared/bootstrap-test authorize can also produce.
// Mirrors perUserOauthAuthModes (same three string values) — kept as its own
// name rather than reused directly since it documents the flow-table's own
// column (flow_mode, not auth_mode) at each call site.
var perUserOauthFlowModes = perUserOauthAuthModes

// GetOauthUserSessionByID retrieves a flow row by its ID
// GetOauthUserSessionByID looks up a per-identity flow row by its own ID —
// fed a caller-supplied ID from a URL path parameter (BuildUpstreamAuthorizeURL,
// mcpsessions.go's loadAuthorizedFlow), so the flow_mode filter matters here
// the same way it does on GetOauthUserTokenByID: without it, an admin-mode
// row (the shared client's or a bootstrap-test's one-time setup flow) could
// be fetched through a per-user-facing endpoint just by guessing/reusing its
// ID. Both current callers are documented as per-user-only.
func (s *RDBConfigStore) GetOauthUserSessionByID(ctx context.Context, id string) (*tables.TableMCPOauthFlow, error) {
	var flow tables.TableMCPOauthFlow
	result := s.ScopedDB(ctx).
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB { return db.Select("client_id, name") }).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Where("id = ? AND flow_mode IN ?", id, perUserOauthFlowModes).First(&flow)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth flow: %w", result.Error)
	}
	return &flow, nil
}

// GetOauthFlowByID is GetOauthUserSessionByID's admin-mode counterpart:
// looks up a flow_mode='admin' row by its own ID. Kept as a separate,
// separately-scoped method rather than widening GetOauthUserSessionByID's
// filter, the same reason ClaimOauthFlowByState is kept separate from
// ClaimOauthUserSessionByState (see that pair's doc comments): a
// caller-supplied flow ID fed to a per-user-facing endpoint must never be
// able to reach an admin-mode row's PKCE/state by guessing or reusing its
// ID. This method exists for the reverse direction: an admin-facing
// endpoint (MCP client reauthorize) building the real upstream authorize
// URL for an admin-mode row, and must never be called from anywhere a
// caller-supplied ID could originate from an untrusted per-user context.
func (s *RDBConfigStore) GetOauthFlowByID(ctx context.Context, id string) (*tables.TableMCPOauthFlow, error) {
	var flow tables.TableMCPOauthFlow
	result := s.DB().WithContext(ctx).Where("id = ? AND flow_mode = ?", id, "admin").First(&flow)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth flow: %w", result.Error)
	}
	return &flow, nil
}

// GetOauthUserSessionByState is a non-mutating lookup by state token, any
// status or flow_mode. Used by callback-error handling to classify and mark
// a flow failed without consuming it the way Claim*ByState does.
func (s *RDBConfigStore) GetOauthUserSessionByState(ctx context.Context, state string) (*tables.TableMCPOauthFlow, error) {
	var flow tables.TableMCPOauthFlow
	result := s.DB().WithContext(ctx).Where("state = ?", state).First(&flow)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth flow by state: %w", result.Error)
	}
	return &flow, nil
}

// ClaimOauthUserSessionByState atomically claims a pending per-identity flow
// row by its state token. Scoped to flow_mode IN ('user','vk','session') so
// it can never claim the flow_mode='admin' row ClaimOauthFlowByState is
// scoped to — the two partition mcp_oauth_flows by flow_mode, so a given
// state can only ever satisfy one of them. Returns nil if the row doesn't
// exist, doesn't match this mode partition, or has already been claimed by
// another request.
func (s *RDBConfigStore) ClaimOauthUserSessionByState(ctx context.Context, state string) (*tables.TableMCPOauthFlow, error) {
	return s.claimOauthFlowByStateAndModes(ctx, state, perUserOauthFlowModes)
}

// ClaimOauthFlowByState is ClaimOauthUserSessionByState's admin-mode
// counterpart, atomically claiming a pending flow_mode='admin' row by state.
// Covers both the one-time shared-client production authorize and a
// per-user client's admin bootstrap-test authorize — the two are
// indistinguishable at this layer (see the FlowMode field comment on
// TableMCPOauthFlow).
func (s *RDBConfigStore) ClaimOauthFlowByState(ctx context.Context, state string) (*tables.TableMCPOauthFlow, error) {
	return s.claimOauthFlowByStateAndModes(ctx, state, []string{"admin"})
}

// claimOauthFlowByStateAndModes is the shared atomic-claim implementation
// behind ClaimOauthUserSessionByState and ClaimOauthFlowByState: look up the
// pending row matching state AND flow_mode IN modes, then atomically
// transition it from "pending" to "claiming" so a concurrent duplicate
// callback can't also grab it.
func (s *RDBConfigStore) claimOauthFlowByStateAndModes(ctx context.Context, state string, modes []string) (*tables.TableMCPOauthFlow, error) {
	// Claim first, read second — not the other way around. A prior
	// read-then-update shape (SELECT the pending row, then UPDATE by id+
	// status) left a window where a concurrent reauth (InitiateUserOAuthFlow)
	// could rewrite the same still-pending row's State/OauthConfigID/
	// CodeVerifier between the two: the UPDATE would still match (same id,
	// still 'pending' at that instant) and this method would return the
	// SELECT's now-stale field values instead of what the row actually holds.
	// Doing the transition atomically in one UPDATE keyed on (state, status)
	// closes that window: it can only succeed against the exact row this
	// state token names, in whatever state it was in at that instant.
	//
	// A per-user callback that checked the browser's cookie puts the hash it matched on ctx
	// (BifrostContextKeyMCPOAuthFlowBrowserBinding), and the claim holds it too: a start from another browser
	// since the check rewrote the hash, and that browser now finishes the flow.
	claim := s.DB().WithContext(ctx).Model(&tables.TableMCPOauthFlow{}).
		Where("state = ? AND status = ? AND flow_mode IN ?", state, "pending", modes)
	if binding, _ := ctx.Value(schemas.BifrostContextKeyMCPOAuthFlowBrowserBinding).(string); binding != "" {
		claim = claim.Where("browser_binding_hash = ?", binding)
	}
	updateResult := claim.Update("status", "claiming")
	if updateResult.Error != nil {
		return nil, fmt.Errorf("failed to claim oauth flow: %w", updateResult.Error)
	}
	if updateResult.RowsAffected == 0 {
		return nil, nil // No matching pending flow, or another request already claimed it.
	}
	// Safe to read fresh now: state is enforced unique at the DB level (see
	// TableMCPOauthFlow.State's doc comment), and the row is already
	// status='claiming', so InitiateUserOAuthFlow's pending-only reuse guard
	// can no longer rewrite it out from under us.
	var flow tables.TableMCPOauthFlow
	if err := s.DB().WithContext(ctx).Where("state = ? AND status = ?", state, "claiming").First(&flow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to load claimed oauth flow: %w", err)
	}
	return &flow, nil
}

// CompleteOauthUserSession deletes the claimed per-identity flow row sessionID
// and stores token, in one transaction, or stores nothing and returns
// ErrNotFound when the row is already gone. The claim alone does not protect
// the write: the code exchange runs between the claim and here, and a revoke
// landing in that window deletes the flow and then the token, so the delete
// below is what decides whether this completion still counts. Whichever of
// the two commits first wins, and a revoke after this commit deletes the token
// it finds.
func (s *RDBConfigStore) CompleteOauthUserSession(ctx context.Context, sessionID string, token *tables.TableMCPOauthToken) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("id = ? AND status = ? AND flow_mode IN ?", sessionID, "claiming", perUserOauthFlowModes).
			Delete(&tables.TableMCPOauthFlow{})
		if result.Error != nil {
			return fmt.Errorf("failed to consume oauth flow: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return s.CreateOauthToken(ctx, token, tx)
	})
}

// GetOauthUserSessionByModeIdentityAndMCPClient returns the flow row bound to
// (mode, identity, mcp_client_id). This is the canonical lookup at flow-init
// time: a binding has one pending row, updated in place by reauth, and may
// briefly have a claiming one beside it; the pending row is returned first,
// then the latest expiry. mode is always one of
// the per-identity modes here (including MCPAuthModeAdmin as of the MCP client
// reauthorize endpoint: scoped by flow_mode='admin' + mcp_client_id alone,
// no identity column).
//
// identity per mode: AuthModeUser=user_id, AuthModeVK=virtual_key_id,
// AuthModeSession=raw session token (hashed for the lookup column).
func (s *RDBConfigStore) GetOauthUserSessionByModeIdentityAndMCPClient(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPOauthFlow, error) {
	if strings.TrimSpace(mcpClientID) == "" {
		return nil, nil
	}
	if mode != schemas.MCPAuthModeAdmin && strings.TrimSpace(identity) == "" {
		return nil, nil
	}
	q := s.DB().WithContext(ctx).Where("mcp_client_id = ?", mcpClientID)
	switch mode {
	case schemas.MCPAuthModeUser:
		q = q.Where("user_id = ?", identity)
	case schemas.MCPAuthModeVK:
		q = q.Where("virtual_key_id = ?", identity)
	case schemas.MCPAuthModeSession:
		q = q.Where("session_id = ?", identity)
	case schemas.MCPAuthModeAdmin:
		q = q.Where("flow_mode = ?", "admin")
	default:
		return nil, fmt.Errorf("unknown auth mode: %s", mode)
	}
	var flow tables.TableMCPOauthFlow
	if err := q.Order("CASE WHEN status = 'pending' THEN 0 ELSE 1 END, expires_at DESC").First(&flow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth flow (mode=%s): %w", mode, err)
	}
	return &flow, nil
}

// CreateOauthUserSession creates a new flow row (any flow_mode, including 'admin').
func (s *RDBConfigStore) CreateOauthUserSession(ctx context.Context, session *tables.TableMCPOauthFlow) error {
	result := s.DB().WithContext(ctx).Create(session)
	if result.Error != nil {
		return fmt.Errorf("failed to create oauth flow: %w", result.Error)
	}
	return nil
}

// UpdateOauthUserSession updates an existing flow row in place.
func (s *RDBConfigStore) UpdateOauthUserSession(ctx context.Context, session *tables.TableMCPOauthFlow) error {
	result := s.DB().WithContext(ctx).Save(session)
	if result.Error != nil {
		return fmt.Errorf("failed to update oauth flow: %w", result.Error)
	}
	return nil
}

// RecordOAuthFlowIssuer writes only a flow's expected issuer, while the flow is still pending with
// state, so a sign-in renewed meanwhile keeps its new state and verifier.
func (s *RDBConfigStore) RecordOAuthFlowIssuer(ctx context.Context, id, state, issuer string, issParameterSupported bool) (bool, error) {
	result := s.DB().WithContext(ctx).Model(&tables.TableMCPOauthFlow{}).
		Where("id = ? AND state = ? AND status = ?", id, state, "pending").
		Updates(map[string]any{"issuer": issuer, "iss_parameter_supported": issParameterSupported})
	if result.Error != nil {
		return false, fmt.Errorf("failed to record the expected issuer on oauth flow %s: %w", id, result.Error)
	}
	return result.RowsAffected > 0, nil
}

// RecordOAuthFlowDestination writes only a flow's origin and return URL, while the flow is still
// pending with state, so a flow a callback has claimed meanwhile is left as it is.
func (s *RDBConfigStore) RecordOAuthFlowDestination(ctx context.Context, id, state, origin, returnURL string) (bool, error) {
	result := s.DB().WithContext(ctx).Model(&tables.TableMCPOauthFlow{}).
		Where("id = ? AND state = ? AND status = ?", id, state, "pending").
		Updates(map[string]any{"origin": origin, "return_url": returnURL})
	if result.Error != nil {
		return false, fmt.Errorf("failed to record the destination on oauth flow %s: %w", id, result.Error)
	}
	return result.RowsAffected > 0, nil
}

// RecordOAuthFlowBrowserBinding writes only the hash that ties a per-user flow to the browser that
// started it, while the flow is still pending with state, so a sign-in renewed meanwhile keeps its
// new state and verifier. Starting the flow again replaces the hash: the latest browser finishes it.
// The row's expiry is read in the same transaction, so the caller's cookie lasts exactly as long as
// the row it binds; if either statement fails the transaction rolls back and the earlier binding
// stays in place.
func (s *RDBConfigStore) RecordOAuthFlowBrowserBinding(ctx context.Context, id, state, bindingHash string) (time.Time, bool, error) {
	var expiresAt time.Time
	var recorded bool
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&tables.TableMCPOauthFlow{}).
			Where("id = ? AND state = ? AND status = ?", id, state, "pending").
			Update("browser_binding_hash", bindingHash)
		if result.Error != nil {
			return fmt.Errorf("failed to record the browser binding on oauth flow %s: %w", id, result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		var flow tables.TableMCPOauthFlow
		if err := tx.Select("expires_at").Where("id = ? AND state = ?", id, state).Take(&flow).Error; err != nil {
			return fmt.Errorf("failed to read the expiry of oauth flow %s: %w", id, err)
		}
		expiresAt, recorded = flow.ExpiresAt, true
		return nil
	})
	if err != nil {
		return time.Time{}, false, err
	}
	return expiresAt, recorded, nil
}

// ---------- Per-User OAuth Token CRUD ----------

// perUserOauthAuthModes is the set of TableMCPOauthToken.AuthMode values that
// identify a per-identity credential row, as opposed to the single
// auth_mode='shared' row an MCP client can also hold. Every method in this
// section filters on this set so a shared credential can never be read,
// mutated, or deleted through a per-user-scoped code path.
var perUserOauthAuthModes = []string{
	string(schemas.MCPAuthModeUser),
	string(schemas.MCPAuthModeVK),
	string(schemas.MCPAuthModeSession),
}

// UpdateOauthUserToken updates an existing per-user OAuth token. Rejects
// rows whose auth_mode isn't one of the per-identity modes so this
// per-user-only API can never be used to silently rewrite a shared token.
func (s *RDBConfigStore) UpdateOauthUserToken(ctx context.Context, token *tables.TableMCPOauthToken) error {
	if !slices.Contains(perUserOauthAuthModes, string(token.AuthMode)) {
		return fmt.Errorf("UpdateOauthUserToken: refusing to save row %s with non-per-user auth_mode %q", token.ID, token.AuthMode)
	}
	result := s.DB().WithContext(ctx).Save(token)
	if result.Error != nil {
		return fmt.Errorf("failed to update oauth user token: %w", result.Error)
	}
	return nil
}

// DeleteOauthUserToken deletes a per-user OAuth token by its ID, and the
// per-user discovery made with it. Scoped to auth_mode IN ('user','vk','session')
// so a caller-supplied ID can never delete a shared credential through this
// per-user-only path.
func (s *RDBConfigStore) DeleteOauthUserToken(ctx context.Context, id string) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var token tables.TableMCPOauthToken
		err := tx.Select("id", "auth_mode", "user_id", "virtual_key_id", "mcp_client_id").
			Where("id = ? AND auth_mode IN ?", id, perUserOauthAuthModes).
			First(&token).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load oauth user token: %w", err)
		}
		if err := tx.Where("id = ?", token.ID).Delete(&tables.TableMCPOauthToken{}).Error; err != nil {
			return fmt.Errorf("failed to delete oauth user token: %w", err)
		}
		return deleteCredentialDiscovery(tx, token.AuthMode, token.UserID, token.VirtualKeyID, token.MCPClientID)
	})
}

// DeleteOauthUserSession hard-deletes a single flow row by primary key.
func (s *RDBConfigStore) DeleteOauthUserSession(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if err := s.DB().WithContext(ctx).Where("id = ?", id).Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
		return fmt.Errorf("failed to delete oauth flow %s: %w", id, err)
	}
	return nil
}

// DeleteOauthUserSessionsByModeIdentityAndMCPClient hard-deletes any flow
// (pending or completed) rows matching the given identity column + MCP client.
// Used by revoke so a subsequent OAuth init for the same identity starts from a clean
// slate instead of upserting the stale row (session mode) or accumulating dead flow
// rows over time (vk/user modes, whose flow rows have random server-generated
// session tokens and therefore never get reused, but linger as 'authorized').
// mode is always a per-identity mode here — an admin flow has no identity
// binding to match against, so the switch below has no 'admin' case.
//
// identity meaning per mode:
//   - AuthModeUser:    user_id
//   - AuthModeVK:      virtual_key_id
//   - AuthModeSession: raw session token (the store hashes for the lookup column)
func (s *RDBConfigStore) DeleteOauthUserSessionsByModeIdentityAndMCPClient(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) error {
	if strings.TrimSpace(identity) == "" || strings.TrimSpace(mcpClientID) == "" {
		return nil
	}
	q := s.DB().WithContext(ctx).Where("mcp_client_id = ?", mcpClientID)
	switch mode {
	case schemas.MCPAuthModeUser:
		q = q.Where("user_id = ?", identity)
	case schemas.MCPAuthModeVK:
		q = q.Where("virtual_key_id = ?", identity)
	case schemas.MCPAuthModeSession:
		q = q.Where("session_id = ?", identity)
	default:
		return fmt.Errorf("unknown auth mode: %s", mode)
	}
	if err := q.Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
		return fmt.Errorf("failed to delete oauth flows (mode=%s): %w", mode, err)
	}
	return nil
}

// GetOauthUserTokenByMode looks up an active per-user OAuth token by a single
// identity dimension. Filters status='active' so orphaned rows never satisfy
// a lookup. Also constrains on auth_mode so a row whose identity column was
// accidentally populated by a different mode's write path cannot leak into a
// mode it doesn't belong to.
func (s *RDBConfigStore) GetOauthUserTokenByMode(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPOauthToken, error) {
	if identity == "" || mcpClientID == "" {
		return nil, nil
	}
	var token tables.TableMCPOauthToken
	var result *gorm.DB
	switch mode {
	case schemas.MCPAuthModeUser:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND user_id = ? AND mcp_client_id = ? AND status = ?", string(schemas.MCPAuthModeUser), identity, mcpClientID, "active").
			First(&token)
	case schemas.MCPAuthModeVK:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND virtual_key_id = ? AND mcp_client_id = ? AND status = ?", string(schemas.MCPAuthModeVK), identity, mcpClientID, "active").
			First(&token)
	case schemas.MCPAuthModeSession:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND session_id = ? AND mcp_client_id = ? AND status = ?", string(schemas.MCPAuthModeSession), identity, mcpClientID, "active").
			First(&token)
	default:
		return nil, fmt.Errorf("unknown auth mode: %s", mode)
	}
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth user token by mode %s: %w", mode, result.Error)
	}
	return &token, nil
}

// statusReasonMaxLen bounds mcp_oauth_tokens.status_reason. A provider's
// rejection body can be a whole error page; the reason travels in every
// client-list response and, through the connection-failure record, in every
// node-state heartbeat, so it is cut here at the one place every writer goes
// through.
const statusReasonMaxLen = 512

// needsReauthColumns is the column set every needs_reauth flip writes: the
// status itself and the reason behind it, so a row never reads needs_reauth
// with a reason left over from an earlier, different transition.
func needsReauthColumns(reason string) map[string]any {
	reason = strings.Join(strings.Fields(reason), " ")
	if runes := []rune(reason); len(runes) > statusReasonMaxLen {
		reason = string(runes[:statusReasonMaxLen-1]) + "…"
	}
	return map[string]any{"status": "needs_reauth", "status_reason": reason}
}

// MarkOauthTokenNeedsReauthIfUnrenewable flips an active row with no refresh token and an expired
// access token to 'needs_reauth', under a row lock so a concurrent reauthorize wins. A per-user
// row's discovery is deleted with the flip, as MarkOauthUserTokenNeedsReauthByID does.
func (s *RDBConfigStore) MarkOauthTokenNeedsReauthIfUnrenewable(ctx context.Context, tokenID string, reason string) (bool, error) {
	if tokenID == "" {
		return false, nil
	}
	marked := false
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current tables.TableMCPOauthToken
		if err := dbForUpdate(tx).Where("id = ?", tokenID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if current.Status != "active" || strings.TrimSpace(current.RefreshToken) != "" ||
			current.ExpiresAt == nil || !time.Now().After(*current.ExpiresAt) {
			return nil
		}
		if err := tx.Model(&tables.TableMCPOauthToken{}).Where("id = ?", tokenID).Updates(needsReauthColumns(reason)).Error; err != nil {
			return err
		}
		marked = true
		return deleteCredentialDiscovery(tx, current.AuthMode, current.UserID, current.VirtualKeyID, current.MCPClientID)
	})
	if err != nil {
		return false, fmt.Errorf("failed to mark oauth token %s needs_reauth: %w", tokenID, err)
	}
	return marked, nil
}

// MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged flips an active row still holding
// redeemedRefreshToken to 'needs_reauth', under a row lock. The comparison runs on the loaded
// model because refresh_token is encrypted at rest. A per-user row's discovery is deleted with
// the flip, as MarkOauthUserTokenNeedsReauthByID does.
func (s *RDBConfigStore) MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged(ctx context.Context, tokenID, redeemedRefreshToken, reason string) (bool, error) {
	if tokenID == "" {
		return false, nil
	}
	marked := false
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current tables.TableMCPOauthToken
		if err := dbForUpdate(tx).Where("id = ?", tokenID).First(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if current.Status != "active" || current.RefreshToken != redeemedRefreshToken {
			return nil
		}
		if err := tx.Model(&tables.TableMCPOauthToken{}).Where("id = ?", tokenID).Updates(needsReauthColumns(reason)).Error; err != nil {
			return err
		}
		marked = true
		return deleteCredentialDiscovery(tx, current.AuthMode, current.UserID, current.VirtualKeyID, current.MCPClientID)
	})
	if err != nil {
		return false, fmt.Errorf("failed to mark oauth token %s needs_reauth: %w", tokenID, err)
	}
	return marked, nil
}

// MarkOauthUserTokenNeedsReauthByID flips status to 'needs_reauth' on a single
// token row, regardless of auth_mode. Called by the unified refresh function
// when the upstream credential is permanently rejected: the row stays
// (preserves audit + binding for re-auth), but is filtered from active
// lookups so the next inference/access triggers a fresh OAuth flow. Not
// scoped by auth_mode (unlike GetOauthUserTokenByID/UpdateOauthUserToken
// below): the ID handed in always comes from an internal lookup already
// (a token row just loaded by its own refresh path), never an arbitrary
// caller-supplied ID, so a 'shared' row is just as safe to flip here as a
// per-identity one. A per-user row's discovery is deleted with the flip: it was
// made with a credential that no longer works.
func (s *RDBConfigStore) MarkOauthUserTokenNeedsReauthByID(ctx context.Context, tokenID string, reason string) error {
	if tokenID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var token tables.TableMCPOauthToken
		err := tx.Select("id", "auth_mode", "user_id", "virtual_key_id", "mcp_client_id").Where("id = ?", tokenID).First(&token).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load oauth user token %s: %w", tokenID, err)
		}
		if err := tx.Model(&tables.TableMCPOauthToken{}).Where("id = ?", tokenID).Updates(needsReauthColumns(reason)).Error; err != nil {
			return fmt.Errorf("failed to mark oauth user token %s needs_reauth: %w", tokenID, err)
		}
		return deleteCredentialDiscovery(tx, token.AuthMode, token.UserID, token.VirtualKeyID, token.MCPClientID)
	})
}

// MarkTokensNeedsReauthByConfigID flips status to 'needs_reauth' on every
// token row bound to an OAuth config, in a single bulk UPDATE — no auth_mode
// filter, unlike MarkOauthUserTokenNeedsReauthByID's single-row counterpart.
// Called when an admin rotates an oauth_configs row's client_id/client_secret:
// every existing holder (shared, per-user, vk, session, admin) loses Bifrost's
// cached credential equally, since rotation is typically security-driven and
// must not leave any holder silently still trusted. Precedent for the
// single-statement bulk UPDATE shape: reconcileVKDirectTokensDB. Every caller's
// discovery of the clients bound to the config is deleted with the flip.
func (s *RDBConfigStore) MarkTokensNeedsReauthByConfigID(ctx context.Context, oauthConfigID string, reason string, tx ...*gorm.DB) error {
	if oauthConfigID == "" {
		return nil
	}
	if len(tx) == 0 {
		return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return s.MarkTokensNeedsReauthByConfigID(ctx, oauthConfigID, reason, tx)
		})
	}
	txDB := tx[0]
	result := txDB.WithContext(ctx).
		Model(&tables.TableMCPOauthToken{}).
		Where("oauth_config_id = ?", oauthConfigID).
		Updates(needsReauthColumns(reason))
	if result.Error != nil {
		return fmt.Errorf("failed to mark tokens needs_reauth for oauth config %s: %w", oauthConfigID, result.Error)
	}
	clients := txDB.Session(&gorm.Session{NewDB: true}).Model(&tables.TableMCPClient{}).Select("client_id").Where("oauth_config_id = ?", oauthConfigID)
	if err := txDB.WithContext(ctx).Where("mcp_client_id IN (?)", clients).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete per-user discoveries for oauth config %s: %w", oauthConfigID, err)
	}
	return nil
}

// MarkAdminExchangeTokenNeedsReauthByMCPClientID flips status to
// 'needs_reauth' on a single row: the token_exchange client's retained admin
// bootstrap credential (auth_mode='admin', mcp_client_id=<id>,
// oauth_config_id=” — see isExchangeBackedTokenRow in framework/oauth2 for
// the same row shape). The oauth_config_id=” filter excludes a
// per_user_oauth client's admin row, which is keyed by mcp_client_id too but
// carries a real oauth_config_id and is already covered by
// MarkTokensNeedsReauthByConfigID. The settings change behind it invalidates
// every caller's exchanged token too (those are never stored), so every
// caller's discovery of the client, made with one, is deleted with the flip.
func (s *RDBConfigStore) MarkAdminExchangeTokenNeedsReauthByMCPClientID(ctx context.Context, mcpClientID string, reason string) error {
	if mcpClientID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&tables.TableMCPOauthToken{}).
			Where("mcp_client_id = ? AND auth_mode = ? AND oauth_config_id = ?", mcpClientID, "admin", "").
			Updates(needsReauthColumns(reason))
		if result.Error != nil {
			return fmt.Errorf("failed to mark admin exchange token needs_reauth for mcp client %s: %w", mcpClientID, result.Error)
		}
		return deleteClientDiscoveries(tx, mcpClientID)
	})
}

// MCPOAuthConfigFields is a fully-resolved set of oauth_configs row values —
// callers (the update-MCP-client API handler and the config.json sync path)
// each apply their own "field not provided means keep the stored value"
// semantics BEFORE constructing this struct; RotateMCPOAuthConfig only
// diffs the fully-resolved values against what's stored and, if anything at
// all differs, applies all of them together and cascades needs_reauth.
//
// UseDiscovery is deliberately absent: TableOauthConfig.UseDiscovery is
// already marked deprecated ("discovery now happens automatically when URLs
// are missing") and nothing reads it, so there is no live behavior to wire
// a rotation path for.
type MCPOAuthConfigFields struct {
	ClientID        *schemas.SecretVar
	ClientSecret    *schemas.SecretVar
	AuthorizeURL    string
	TokenURL        string
	RegistrationURL string // "" means no registration URL stored (maps to a nil *string on the row)
	Resource        string
	Scopes          []string
	RedirectURI     string // "" keeps the stored redirect_uri

	// The authorization-server binding; callers that do not set it resolve it with KeepBinding.
	Issuer                 string
	IssParameterSupported  bool
	DynamicallyRegistered  bool
	ClientMetadataDocument bool // the client_id is Bifrost's own metadata document, which follows its configured URL

	ExpectedIssuer   *string // when set, applies only while the stored issuer still equals it (ErrOAuthConfigChanged otherwise)
	ExpectedClientID *string // when set, applies only while the stored client_id still equals it (ErrOAuthConfigChanged otherwise)
}

// KeepBinding resolves the binding fields for a caller that does not set them (the update-MCP-client
// API handler and the config.json sync path): the issuer stays while the client_id and the authorize and
// token endpoints do, and the dynamic-registration flag stays with the client_id it describes. New
// credentials or endpoints drop the issuer; the next sign-in adopts the one its token endpoint belongs to.
func (fields *MCPOAuthConfigFields) KeepBinding(existingOauthConfig *tables.TableOauthConfig) {
	if existingOauthConfig == nil {
		return
	}
	sameClient := fields.ClientID.Equals(existingOauthConfig.ClientID)
	if sameClient && fields.AuthorizeURL == existingOauthConfig.AuthorizeURL && fields.TokenURL == existingOauthConfig.TokenURL {
		fields.Issuer, fields.IssParameterSupported = existingOauthConfig.Issuer, existingOauthConfig.IssParameterSupported
	}
	if sameClient {
		fields.DynamicallyRegistered = existingOauthConfig.DynamicallyRegistered
		fields.ClientMetadataDocument = existingOauthConfig.ClientMetadataDocument
	}
}

// DiffersFrom reports whether ANY field in fields differs from what's
// currently stored on existingOauthConfig. Exported so callers that need to
// know "would this actually rotate" before deciding something else (e.g. the
// update-MCP-client API handler rejects rotating while disabling a client,
// but must not reject a no-op resubmission paired with a disable) can check
// without duplicating this comparison logic — RotateMCPOAuthConfig uses this
// same method internally.
func (fields MCPOAuthConfigFields) DiffersFrom(existingOauthConfig *tables.TableOauthConfig) bool {
	if existingOauthConfig == nil {
		return true
	}

	var existingScopes []string
	if existingOauthConfig.Scopes != "" {
		_ = json.Unmarshal([]byte(existingOauthConfig.Scopes), &existingScopes)
	}
	newScopesSorted := slices.Clone(fields.Scopes)
	slices.Sort(newScopesSorted)
	existingScopesSorted := slices.Clone(existingScopes)
	slices.Sort(existingScopesSorted)

	existingRegistrationURL := ""
	if existingOauthConfig.RegistrationURL != nil {
		existingRegistrationURL = *existingOauthConfig.RegistrationURL
	}

	return !fields.ClientID.Equals(existingOauthConfig.ClientID) ||
		!fields.ClientSecret.Equals(existingOauthConfig.ClientSecret) ||
		fields.AuthorizeURL != existingOauthConfig.AuthorizeURL ||
		fields.TokenURL != existingOauthConfig.TokenURL ||
		fields.RegistrationURL != existingRegistrationURL ||
		fields.Resource != existingOauthConfig.Resource ||
		(fields.RedirectURI != "" && fields.RedirectURI != existingOauthConfig.RedirectURI) ||
		!slices.Equal(newScopesSorted, existingScopesSorted) ||
		// A new issuer is a new authorization server even at the same URLs; "" means not provided.
		(fields.Issuer != "" && fields.Issuer != existingOauthConfig.Issuer)
}

// RotateMCPOAuthConfig updates every field of an oauth_configs row in place
// when ANY of them differs from what's stored, and — only when something
// actually changed — cascades every token bound to that config to
// needs_reauth in the same transaction, regardless of which auth_mode holds
// it (shared/user/vk/session/admin alike).
//
// Every field is treated uniformly on purpose: a changed authorize_url or
// token_url can point a client at a different identity provider entirely,
// and a changed scopes/resource set means already-issued tokens were
// consented under permissions that no longer match — cascading needs_reauth
// for those is exactly as necessary as it is for client_id/client_secret.
// Erring toward over-invalidating a session is the safer default here, not
// a heavier one.
//
// Shared by the update-MCP-client API handler and the config.json sync path
// so OAuth config changes behave identically from both entry points.
//
// existingOauthConfig is assigned CLONES of fields.ClientID/ClientSecret,
// not the caller's own pointers: UpdateOauthConfig's GORM Save triggers
// TableOauthConfig.BeforeSave, which encrypts ClientSecret.Val in place when
// encryption is enabled. Aliasing would silently turn the caller's own
// SecretVar (e.g. the request body's or a reused authorizedOauth row's) into
// ciphertext as a side effect of this call.
//
// Returns whether a rotation actually happened.
func (s *RDBConfigStore) RotateMCPOAuthConfig(ctx context.Context, existingOauthConfig *tables.TableOauthConfig, fields MCPOAuthConfigFields) (bool, error) {
	if existingOauthConfig == nil {
		return false, fmt.Errorf("oauth config is nil")
	}
	if !fields.DiffersFrom(existingOauthConfig) {
		return false, nil
	}

	existingOauthConfig.ClientID = fields.ClientID.Clone()
	existingOauthConfig.ClientSecret = fields.ClientSecret.Clone()
	existingOauthConfig.AuthorizeURL = fields.AuthorizeURL
	existingOauthConfig.TokenURL = fields.TokenURL
	if fields.RegistrationURL == "" {
		existingOauthConfig.RegistrationURL = nil
	} else {
		registrationURL := fields.RegistrationURL
		existingOauthConfig.RegistrationURL = &registrationURL
	}
	existingOauthConfig.Resource = fields.Resource
	if fields.RedirectURI != "" {
		existingOauthConfig.RedirectURI = fields.RedirectURI
	}
	existingOauthConfig.Issuer = fields.Issuer
	existingOauthConfig.IssParameterSupported = fields.IssParameterSupported
	existingOauthConfig.DynamicallyRegistered = fields.DynamicallyRegistered
	existingOauthConfig.ClientMetadataDocument = fields.ClientMetadataDocument
	if len(fields.Scopes) == 0 {
		existingOauthConfig.Scopes = ""
	} else {
		scopesJSON, marshalErr := json.Marshal(fields.Scopes)
		if marshalErr != nil {
			return false, fmt.Errorf("failed to encode scopes: %w", marshalErr)
		}
		existingOauthConfig.Scopes = string(scopesJSON)
	}

	oauthConfigID := existingOauthConfig.ID
	err := s.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Claims the row: a concurrent rotation from the same client_id waits on it, then matches nothing.
		if fields.ExpectedClientID != nil {
			result := tx.Model(&tables.TableOauthConfig{}).
				Where("id = ? AND client_id = ?", oauthConfigID, *fields.ExpectedClientID).
				Update("client_id", *fields.ExpectedClientID)
			if result.Error != nil {
				return fmt.Errorf("failed to claim oauth config: %w", result.Error)
			}
			if result.RowsAffected == 0 {
				return ErrOAuthConfigChanged
			}
		}
		// Claims the row: a concurrent rebind from the same issuer waits on it, then matches nothing.
		if fields.ExpectedIssuer != nil {
			result := tx.Model(&tables.TableOauthConfig{}).
				Where("id = ? AND COALESCE(issuer, '') = ?", oauthConfigID, *fields.ExpectedIssuer).
				Update("issuer", *fields.ExpectedIssuer)
			if result.Error != nil {
				return fmt.Errorf("failed to claim oauth config: %w", result.Error)
			}
			if result.RowsAffected == 0 {
				return ErrOAuthConfigChanged
			}
		}
		if err := s.UpdateOauthConfig(ctx, existingOauthConfig, tx); err != nil {
			return fmt.Errorf("failed to update oauth config: %w", err)
		}
		if err := s.MarkTokensNeedsReauthByConfigID(ctx, oauthConfigID, "OAuth client credentials were rotated; tokens issued under the previous credentials must be re-authorized", tx); err != nil {
			return fmt.Errorf("failed to invalidate existing tokens: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

// BindOAuthConfigIssuer records the authorization server issuer an oauth config is bound to, writing
// only issuer and iss_parameter_supported, and only while the stored issuer and token_url are still
// the expected ones. It reports whether the row matched.
func (s *RDBConfigStore) BindOAuthConfigIssuer(ctx context.Context, id, expectedIssuer, expectedTokenURL, issuer string, issParameterSupported bool) (bool, error) {
	result := s.DB().WithContext(ctx).Model(&tables.TableOauthConfig{}).
		Where("id = ? AND COALESCE(issuer, '') = ? AND token_url = ?", id, expectedIssuer, expectedTokenURL).
		Updates(map[string]any{"issuer": issuer, "iss_parameter_supported": issParameterSupported})
	if result.Error != nil {
		return false, fmt.Errorf("failed to bind oauth config %s to its authorization server: %w", id, result.Error)
	}
	return result.RowsAffected > 0, nil
}

// GetOauthUserTokenByID looks up a single per-user token row by primary key.
// Returns nil, nil when not found. Filtered to auth_mode IN
// ('user','vk','session'): the sessions handler feeds this an ID taken
// directly from a URL path parameter and then dispatches on the returned
// row's AuthMode to decide how to re-authenticate or revoke it, so a
// caller-supplied ID that happened to belong to a 'shared' row must not be
// readable through an endpoint scoped to per-user credentials only.
func (s *RDBConfigStore) GetOauthUserTokenByID(ctx context.Context, id string) (*tables.TableMCPOauthToken, error) {
	if id == "" {
		return nil, nil
	}
	var token tables.TableMCPOauthToken
	if err := s.ScopedDB(ctx).Where("id = ? AND auth_mode IN ?", id, perUserOauthAuthModes).First(&token).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get oauth user token by id %s: %w", id, err)
	}
	return &token, nil
}

// ListOauthUserTokens returns per-user token rows matching params, regardless
// of status. The sessions tab UI renders distinct affordances per state;
// default status filtering here would only hide rows the user needs to see
// (especially needs_reauth). Runtime lookups apply their own status='active'
// filter and don't use this. Pagination is handler-side because cross-table
// de-dup with the pending-session list happens after the merge. Always
// excludes auth_mode='shared' so the shared credential never leaks into the
// per-identity sessions UI.
func (s *RDBConfigStore) ListOauthUserTokens(ctx context.Context, params MCPSessionsFilterParams) ([]tables.TableMCPOauthToken, error) {
	query := s.ScopedDB(ctx).Model(&tables.TableMCPOauthToken{}).
		Where("mcp_oauth_tokens.auth_mode IN ?", perUserOauthAuthModes)
	query = applyMCPSessionFilters(query, params, mcpSessionFilterTable{
		table:          "mcp_oauth_tokens",
		authModeColumn: "auth_mode",
	})
	var tokens []tables.TableMCPOauthToken
	if err := query.
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB {
			return db.Select("client_id, name, per_user_discovery, pending_verification")
		}).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_oauth_tokens.created_at DESC").
		Find(&tokens).Error; err != nil {
		return nil, fmt.Errorf("failed to list oauth user tokens: %w", err)
	}
	return tokens, nil
}

// ListPendingOauthUserSessions returns pending per-identity OAuth flow rows
// matching params whose expiry is in the future. Companion to
// ListOauthUserTokens. Always excludes flow_mode='admin' so an admin-mode
// flow row (the shared client's production authorize, or a per-user
// client's bootstrap-test authorize) never leaks into the per-identity
// sessions UI — mirrors ListOauthUserTokens' auth_mode='shared' exclusion.
func (s *RDBConfigStore) ListPendingOauthUserSessions(ctx context.Context, params MCPSessionsFilterParams) ([]tables.TableMCPOauthFlow, error) {
	query := s.ScopedDB(ctx).Model(&tables.TableMCPOauthFlow{}).
		Where("mcp_oauth_flows.status = ? AND mcp_oauth_flows.expires_at > ?", "pending", time.Now()).
		Where("mcp_oauth_flows.flow_mode IN ?", perUserOauthFlowModes)
	query = applyMCPSessionFilters(query, params, mcpSessionFilterTable{
		table:          "mcp_oauth_flows",
		authModeColumn: "flow_mode",
	})
	var flows []tables.TableMCPOauthFlow
	if err := query.
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB { return db.Select("client_id, name, per_user_discovery") }).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_oauth_flows.created_at DESC").
		Find(&flows).Error; err != nil {
		return nil, fmt.Errorf("failed to list pending oauth flows: %w", err)
	}
	return flows, nil
}

// DeleteExpiredOauthUserSessions hard-deletes pending and claiming OAuth flow
// rows whose ExpiresAt has passed. Including 'claiming' covers callbacks that
// died after a Claim*ByState call flipped the status — otherwise that row
// outlives its expiry and any new flow init for the same (mode, identity,
// mcp_client) binding keeps seeing the dead row. Deliberately unfiltered by
// flow_mode, unlike the per-identity-only methods above: a stuck admin flow
// (e.g. an abandoned shared-client authorize) is exactly as safe and useful
// to sweep on expiry as a per-identity one — there's no analogous risk here
// to the one auth_mode='shared' orphan-sweep guard exists for on the token
// table, since this method only ever deletes rows already in a dead-end
// pending/claiming state, never a live credential.
func (s *RDBConfigStore) DeleteExpiredOauthUserSessions(ctx context.Context) (int64, error) {
	result := s.DB().WithContext(ctx).
		Where("expires_at < ? AND status IN ?", time.Now(), []string{"pending", "claiming"}).
		Delete(&tables.TableMCPOauthFlow{})
	if result.Error != nil {
		return 0, fmt.Errorf("failed to delete expired oauth flows: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// abandonedOauthConfigSweepBatch caps the rows one DeleteAbandonedOauthConfigs call removes.
const abandonedOauthConfigSweepBatch = 500

// DeleteAbandonedOauthConfigs hard-deletes oauth_configs rows left behind by
// a bootstrap authorize that never completed: an install whose popup was
// closed ('pending'), one whose callback came too late or whose token
// exchange failed ('failed'), and the previous row of a config.json client
// whose initiate-verification was retried (the client now points at a newer
// row). A row qualifies only when it is older than olderThan, no MCP client
// references it, no flow for it is still live, and no token row points at
// it. Neither status can become 'authorized' again without a live flow, so
// such a row is dead.
//
// config_mcp_clients.oauth_config_id cascades, so deleting a referenced row
// would delete its MCP client too. The eligible rows are first locked FOR
// UPDATE, then re-read and deleted with the same reference checks. On
// Postgres READ COMMITTED the locking read evaluates NOT EXISTS against the
// snapshot it started with, so a client insert that commits while it waits
// on the row lock is invisible to it; the re-read takes a fresh snapshot and
// sees that client, and the lock stops any new one from linking afterwards.
// The rows are deleted as a slice so the vault remove callback sees each
// row's ID and clears any client secret it owns. At most
// abandonedOauthConfigSweepBatch rows go per call, which keeps the IN clause
// under the database's bound-parameter limit; later sweep ticks drain a
// larger backlog. Skipped silently when olderThan is zero or negative.
func (s *RDBConfigStore) DeleteAbandonedOauthConfigs(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	now := time.Now()
	abandoned := func(db *gorm.DB) *gorm.DB {
		return db.
			Where("status IN ? AND created_at < ?", []string{"pending", "failed"}, now.Add(-olderThan)).
			Where("NOT EXISTS (SELECT 1 FROM config_mcp_clients WHERE config_mcp_clients.oauth_config_id = oauth_configs.id)").
			Where("NOT EXISTS (SELECT 1 FROM mcp_oauth_flows WHERE mcp_oauth_flows.oauth_config_id = oauth_configs.id AND mcp_oauth_flows.expires_at >= ?)", now).
			Where("NOT EXISTS (SELECT 1 FROM mcp_oauth_tokens WHERE mcp_oauth_tokens.oauth_config_id = oauth_configs.id)")
	}
	var deleted int64
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []string
		if err := dbForUpdate(tx.Model(&tables.TableOauthConfig{}).Scopes(abandoned)).
			Order("created_at").Limit(abandonedOauthConfigSweepBatch).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		var rows []tables.TableOauthConfig
		if err := tx.Scopes(abandoned).Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		result := tx.Scopes(abandoned).Delete(&rows)
		if result.Error != nil {
			return result.Error
		}
		deleted = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed to delete abandoned oauth configs: %w", err)
	}
	return deleted, nil
}

// DeleteOrphanedOauthUserTokens hard-deletes token rows that have been in
// 'orphaned' state longer than olderThan. Skipped silently when olderThan
// is zero or negative. Scoped to auth_mode IN ('user','vk','session') — a
// shared token can't reach status='orphaned' today (only VK/grant
// reconciliation sets it, and that only ever touches vk-mode rows), but the
// filter is here so that stays true by construction rather than by
// coincidence now that shared tokens share this table.
func (s *RDBConfigStore) DeleteOrphanedOauthUserTokens(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-olderThan)
	var deleted int64
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		swept := func(db *gorm.DB) *gorm.DB {
			return db.Model(&tables.TableMCPOauthToken{}).
				Where("mcp_oauth_tokens.status = ? AND mcp_oauth_tokens.updated_at < ? AND mcp_oauth_tokens.auth_mode IN ?", "orphaned", cutoff, perUserOauthAuthModes)
		}
		if err := deleteDiscoveriesOfCredentials(tx, swept(tx.Session(&gorm.Session{NewDB: true})), "mcp_oauth_tokens"); err != nil {
			return err
		}
		result := swept(tx).Delete(&tables.TableMCPOauthToken{})
		if result.Error != nil {
			return fmt.Errorf("failed to delete orphaned oauth user tokens: %w", result.Error)
		}
		deleted = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// ---------- Per-User MCP Header Credentials ----------

// GetMCPPerUserHeaderCredentialByMode looks up a usable per-user header
// credential by a single identity dimension. Returns both 'active' and
// 'needs_update' rows; the runtime resolver's missing-keys check
// distinguishes them — needs_update rows that genuinely lack keys for the
// current schema trigger the auth-required flow, while rows where the
// schema only narrowed still satisfy and get used. Orphaned rows are
// filtered at SQL because they mean the user lost grant: neither runtime
// resolution nor the flow-detail prefill UX should surface them. Mirrors
// GetOauthUserTokenByMode (which is stricter — OAuth has no needs_update
// equivalent because tokens are opaque and resubmission is the full IdP
// dance). mode can also be MCPAuthModeAdmin: the retained bootstrap
// credential has no per-caller identity, so that case is scoped by
// mcp_client_id + auth_mode='admin' alone.
func (s *RDBConfigStore) GetMCPPerUserHeaderCredentialByMode(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPPerUserHeaderCredential, error) {
	if mcpClientID == "" {
		return nil, nil
	}
	if mode != schemas.MCPAuthModeAdmin && identity == "" {
		return nil, nil
	}
	var cred tables.TableMCPPerUserHeaderCredential
	var result *gorm.DB
	statuses := []string{"active", "needs_update"}
	switch mode {
	case schemas.MCPAuthModeUser:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND user_id = ? AND mcp_client_id = ? AND status IN ?", string(schemas.MCPAuthModeUser), identity, mcpClientID, statuses).
			First(&cred)
	case schemas.MCPAuthModeVK:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND virtual_key_id = ? AND mcp_client_id = ? AND status IN ?", string(schemas.MCPAuthModeVK), identity, mcpClientID, statuses).
			First(&cred)
	case schemas.MCPAuthModeSession:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND session_id = ? AND mcp_client_id = ? AND status IN ?", string(schemas.MCPAuthModeSession), identity, mcpClientID, statuses).
			First(&cred)
	case schemas.MCPAuthModeAdmin:
		result = s.DB().WithContext(ctx).
			Where("auth_mode = ? AND mcp_client_id = ? AND status IN ?", "admin", mcpClientID, statuses).
			First(&cred)
	default:
		return nil, fmt.Errorf("unknown auth mode: %s", mode)
	}
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get mcp per-user header credential by mode %s: %w", mode, result.Error)
	}
	return &cred, nil
}

// GetMCPPerUserHeaderCredentialByID looks up a single row by primary key.
// Returns nil, nil when not found.
func (s *RDBConfigStore) GetMCPPerUserHeaderCredentialByID(ctx context.Context, id string) (*tables.TableMCPPerUserHeaderCredential, error) {
	if id == "" {
		return nil, nil
	}
	var cred tables.TableMCPPerUserHeaderCredential
	if err := s.ScopedDB(ctx).Where("id = ?", id).First(&cred).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get mcp per-user header credential by id %s: %w", id, err)
	}
	return &cred, nil
}

// GetAdminMCPPerUserHeaderCredentialsByClientIDs is the batch counterpart of
// GetMCPPerUserHeaderCredentialByMode's admin branch, styled after
// GetOauthConfigsByIDs: one query resolving the retained admin-mode header
// credential for each of the given MCP client IDs, keyed by MCPClientID.
// Not filtered by status: callers inspect cred.Status themselves (the
// registry list projects 'needs_update' rows into a response-only state).
// Clients with no admin row are simply absent from the map. Empty input
// returns an empty map without querying.
func (s *RDBConfigStore) GetAdminMCPPerUserHeaderCredentialsByClientIDs(ctx context.Context, mcpClientIDs []string) (map[string]*tables.TableMCPPerUserHeaderCredential, error) {
	if len(mcpClientIDs) == 0 {
		return map[string]*tables.TableMCPPerUserHeaderCredential{}, nil
	}
	var creds []tables.TableMCPPerUserHeaderCredential
	if err := s.DB().WithContext(ctx).
		Where("mcp_client_id IN ? AND auth_mode = ?", mcpClientIDs, "admin").
		Find(&creds).Error; err != nil {
		return nil, fmt.Errorf("failed to batch-get admin mcp per-user header credentials: %w", err)
	}
	result := make(map[string]*tables.TableMCPPerUserHeaderCredential, len(creds))
	for i := range creds {
		result[creds[i].MCPClientID] = &creds[i]
	}
	return result, nil
}

// UpsertMCPPerUserHeaderCredential atomically inserts or updates a credential
// row keyed by (auth_mode, identity, mcp_client_id) — or, for auth_mode='admin',
// by mcp_client_id alone, since the retained bootstrap-verification credential
// has no per-caller identity. Mirrors CreateOauthToken's per-identity upsert
// branches — the row represents the (identity, mcp_client) binding, so a
// re-submit preserves CreatedAt.
func (s *RDBConfigStore) UpsertMCPPerUserHeaderCredential(ctx context.Context, cred *tables.TableMCPPerUserHeaderCredential) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return upsertMCPPerUserHeaderCredential(tx, cred)
	})
}

// upsertMCPPerUserHeaderCredential is UpsertMCPPerUserHeaderCredential's body,
// run on tx so a caller can make it part of a larger write.
func upsertMCPPerUserHeaderCredential(tx *gorm.DB, cred *tables.TableMCPPerUserHeaderCredential) error {
	var existing tables.TableMCPPerUserHeaderCredential
	var lookupErr error
	switch {
	case cred.AuthMode == string(schemas.MCPAuthModeAdmin) && cred.MCPClientID != "":
		lookupErr = dbForUpdate(tx).
			Where("auth_mode = ? AND mcp_client_id = ?", "admin", cred.MCPClientID).
			First(&existing).Error
	case cred.UserID != nil && *cred.UserID != "":
		lookupErr = dbForUpdate(tx).
			Where("auth_mode = ? AND user_id = ? AND mcp_client_id = ?", string(schemas.MCPAuthModeUser), *cred.UserID, cred.MCPClientID).
			First(&existing).Error
	case cred.VirtualKeyID != nil && *cred.VirtualKeyID != "":
		lookupErr = dbForUpdate(tx).
			Where("auth_mode = ? AND virtual_key_id = ? AND mcp_client_id = ?", string(schemas.MCPAuthModeVK), *cred.VirtualKeyID, cred.MCPClientID).
			First(&existing).Error
	case cred.SessionID != "":
		lookupErr = dbForUpdate(tx).
			Where("auth_mode = ? AND session_id = ? AND mcp_client_id = ?", string(schemas.MCPAuthModeSession), cred.SessionID, cred.MCPClientID).
			First(&existing).Error
	default:
		lookupErr = gorm.ErrRecordNotFound
	}

	if lookupErr == nil {
		cred.ID = existing.ID
		cred.CreatedAt = existing.CreatedAt
		return tx.Save(cred).Error
	}
	if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to query mcp per-user header credential: %w", lookupErr)
	}
	if cred.ID == "" {
		cred.ID = uuid.New().String()
	}
	if err := tx.Create(cred).Error; err != nil {
		return fmt.Errorf("failed to create mcp per-user header credential: %w", err)
	}
	return nil
}

// DeleteMCPPerUserHeaderCredential removes a credential row by its primary key,
// and the per-user discovery made with it.
func (s *RDBConfigStore) DeleteMCPPerUserHeaderCredential(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var cred tables.TableMCPPerUserHeaderCredential
		err := tx.Select("id", "auth_mode", "user_id", "virtual_key_id", "mcp_client_id").Where("id = ?", id).First(&cred).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to load mcp per-user header credential: %w", err)
		}
		if err := tx.Where("id = ?", cred.ID).Delete(&tables.TableMCPPerUserHeaderCredential{}).Error; err != nil {
			return fmt.Errorf("failed to delete mcp per-user header credential: %w", err)
		}
		return deleteCredentialDiscovery(tx, cred.AuthMode, cred.UserID, cred.VirtualKeyID, cred.MCPClientID)
	})
}

// ListMCPPerUserHeaderCredentials returns credential rows matching params,
// regardless of status. The sessions UI surfaces non-active states
// (needs_update / orphaned) with distinct affordances; default status
// filtering here would only hide rows the user needs to act on. Runtime
// lookups apply their own status='active' filter and don't go through
// this method.
func (s *RDBConfigStore) ListMCPPerUserHeaderCredentials(ctx context.Context, params MCPSessionsFilterParams) ([]tables.TableMCPPerUserHeaderCredential, error) {
	// Always excludes auth_mode='admin' so the retained admin discovery
	// credential never leaks into the per-identity sessions UI, mirroring
	// ListOauthUserTokens' auth_mode scoping.
	query := s.ScopedDB(ctx).Model(&tables.TableMCPPerUserHeaderCredential{}).
		Where("mcp_per_user_header_credentials.auth_mode IN ?", perUserOauthAuthModes)
	query = applyMCPSessionFilters(query, params, mcpSessionFilterTable{
		table:          "mcp_per_user_header_credentials",
		authModeColumn: "auth_mode",
	})
	var creds []tables.TableMCPPerUserHeaderCredential
	if err := query.
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB {
			return db.Select("client_id, name, per_user_discovery, pending_verification")
		}).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_per_user_header_credentials.created_at DESC").
		Find(&creds).Error; err != nil {
		return nil, fmt.Errorf("failed to list mcp per-user header credentials: %w", err)
	}
	return creds, nil
}

// MarkMCPPerUserHeaderCredentialsNeedsUpdate flips status to 'needs_update'
// for every active row tied to mcpClientID, and deletes every caller's
// discovery of it. Called when the admin changes PerUserHeaderKeys on the MCP
// client config.
func (s *RDBConfigStore) MarkMCPPerUserHeaderCredentialsNeedsUpdate(ctx context.Context, mcpClientID string) error {
	if mcpClientID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&tables.TableMCPPerUserHeaderCredential{}).
			Where("mcp_client_id = ? AND status = ?", mcpClientID, "active").
			Update("status", "needs_update")
		if result.Error != nil {
			return fmt.Errorf("failed to mark mcp per-user header credentials needs_update for client %s: %w", mcpClientID, result.Error)
		}
		return deleteClientDiscoveries(tx, mcpClientID)
	})
}

// DeleteOrphanedMCPPerUserHeaderCredentials hard-deletes rows in 'orphaned'
// state longer than olderThan. Skipped silently when olderThan is zero or
// negative.
func (s *RDBConfigStore) DeleteOrphanedMCPPerUserHeaderCredentials(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-olderThan)
	var deleted int64
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		swept := func(db *gorm.DB) *gorm.DB {
			return db.Model(&tables.TableMCPPerUserHeaderCredential{}).
				Where("mcp_per_user_header_credentials.status = ? AND mcp_per_user_header_credentials.updated_at < ?", "orphaned", cutoff)
		}
		if err := deleteDiscoveriesOfCredentials(tx, swept(tx.Session(&gorm.Session{NewDB: true})), "mcp_per_user_header_credentials"); err != nil {
			return err
		}
		result := swept(tx).Delete(&tables.TableMCPPerUserHeaderCredential{})
		if result.Error != nil {
			return fmt.Errorf("failed to delete orphaned mcp per-user header credentials: %w", result.Error)
		}
		deleted = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// CreateMCPPerUserHeaderFlow persists a pending per-user-headers submission
// flow row. ID is set by the caller (typically a fresh UUID).
func (s *RDBConfigStore) CreateMCPPerUserHeaderFlow(ctx context.Context, flow *tables.TableMCPPerUserHeaderFlow) error {
	if flow == nil {
		return fmt.Errorf("flow is nil")
	}
	if err := s.DB().WithContext(ctx).Create(flow).Error; err != nil {
		return fmt.Errorf("failed to create mcp per-user header flow: %w", err)
	}
	return nil
}

// GetMCPPerUserHeaderFlowByID looks up a flow row by primary key.
// Returns nil, nil when not found.
func (s *RDBConfigStore) GetMCPPerUserHeaderFlowByID(ctx context.Context, id string) (*tables.TableMCPPerUserHeaderFlow, error) {
	if id == "" {
		return nil, nil
	}
	var flow tables.TableMCPPerUserHeaderFlow
	if err := s.ScopedDB(ctx).
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB {
			// encryption_status is required for TableMCPClient.AfterFind to
			// decrypt headers_json in encrypted deployments — omitting it
			// makes the preload return ciphertext and breaks flowSubmit's
			// VerifyHeadersConnection path which reads config.Headers.
			return db.Select("client_id, name, headers_json, allowed_extra_headers_json, per_user_header_keys_json, encryption_status")
		}).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Where("id = ?", id).First(&flow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get mcp per-user header flow by id %s: %w", id, err)
	}
	return &flow, nil
}

// DeleteMCPPerUserHeaderFlow hard-deletes a single flow row by primary key.
// Called on revoke (a successful submit consumes its row through
// CompleteMCPPerUserHeaderFlow); no-op when the row is absent so
// terminal-state transitions are idempotent.
func (s *RDBConfigStore) DeleteMCPPerUserHeaderFlow(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if err := s.DB().WithContext(ctx).Where("id = ?", id).Delete(&tables.TableMCPPerUserHeaderFlow{}).Error; err != nil {
		return fmt.Errorf("failed to delete mcp per-user header flow %s: %w", id, err)
	}
	return nil
}

// CompleteMCPPerUserHeaderFlow deletes the submission flow row flowID and
// upserts cred, in one transaction, or stores nothing and returns ErrNotFound
// when the row is already gone. Submit verifies the values against the
// upstream between loading the flow and here, and a revoke landing in that
// window deletes the binding's flows and then its credential, so the delete
// below is what decides whether this submit still counts. It also lets only
// one of two concurrent submits of the same flow store its values.
func (s *RDBConfigStore) CompleteMCPPerUserHeaderFlow(ctx context.Context, flowID string, cred *tables.TableMCPPerUserHeaderCredential) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("id = ?", flowID).Delete(&tables.TableMCPPerUserHeaderFlow{})
		if result.Error != nil {
			return fmt.Errorf("failed to consume mcp per-user header flow: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return upsertMCPPerUserHeaderCredential(tx, cred)
	})
}

// GetMCPPerUserHeaderFlowByModeIdentityAndMCPClient returns the canonical
// pending flow row for the (mode, identity, mcp_client) triple, or nil
// when none exists. Mirrors GetOauthUserSessionByModeIdentityAndMCPClient.
// Used by InitiateUserSubmissionFlow to keep at most one pending row per
// binding (re-init updates in place instead of inserting a duplicate).
func (s *RDBConfigStore) GetMCPPerUserHeaderFlowByModeIdentityAndMCPClient(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPPerUserHeaderFlow, error) {
	if identity == "" || mcpClientID == "" {
		return nil, nil
	}
	q := s.DB().WithContext(ctx).
		Where("flow_mode = ? AND mcp_client_id = ?", string(mode), mcpClientID)
	switch mode {
	case schemas.MCPAuthModeUser:
		q = q.Where("user_id = ?", identity)
	case schemas.MCPAuthModeVK:
		q = q.Where("virtual_key_id = ?", identity)
	case schemas.MCPAuthModeSession:
		q = q.Where("session_id = ?", identity)
	default:
		return nil, fmt.Errorf("unknown auth mode: %s", mode)
	}
	var flow tables.TableMCPPerUserHeaderFlow
	if err := q.First(&flow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get mcp per-user header flow by mode/identity/mcp_client: %w", err)
	}
	return &flow, nil
}

// UpdateMCPPerUserHeaderFlow updates a flow row in place.
func (s *RDBConfigStore) UpdateMCPPerUserHeaderFlow(ctx context.Context, flow *tables.TableMCPPerUserHeaderFlow) error {
	if flow == nil || flow.ID == "" {
		return fmt.Errorf("flow id is required")
	}
	if err := s.DB().WithContext(ctx).Save(flow).Error; err != nil {
		return fmt.Errorf("failed to update mcp per-user header flow: %w", err)
	}
	return nil
}

// DeleteMCPPerUserHeaderFlowsByModeIdentityAndMCPClient hard-deletes any
// flow rows matching the binding. Mirrors
// DeleteOauthUserSessionsByModeIdentityAndMCPClient.
func (s *RDBConfigStore) DeleteMCPPerUserHeaderFlowsByModeIdentityAndMCPClient(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) error {
	if identity == "" || mcpClientID == "" {
		return nil
	}
	q := s.DB().WithContext(ctx).
		Where("flow_mode = ? AND mcp_client_id = ?", string(mode), mcpClientID)
	switch mode {
	case schemas.MCPAuthModeUser:
		q = q.Where("user_id = ?", identity)
	case schemas.MCPAuthModeVK:
		q = q.Where("virtual_key_id = ?", identity)
	case schemas.MCPAuthModeSession:
		q = q.Where("session_id = ?", identity)
	default:
		return fmt.Errorf("unknown auth mode: %s", mode)
	}
	if err := q.Delete(&tables.TableMCPPerUserHeaderFlow{}).Error; err != nil {
		return fmt.Errorf("failed to delete mcp per-user header flows by mode/identity/mcp_client: %w", err)
	}
	return nil
}

// ListPendingMCPPerUserHeaderFlows returns pending header-submission flow rows
// matching params whose expiry is in the future. Uses ScopedDB so a
// query-scope stashed on ctx (if any) narrows the result; otherwise returns
// every matching pending row. Mirrors ListPendingOauthUserSessions.
func (s *RDBConfigStore) ListPendingMCPPerUserHeaderFlows(ctx context.Context, params MCPSessionsFilterParams) ([]tables.TableMCPPerUserHeaderFlow, error) {
	query := s.ScopedDB(ctx).Model(&tables.TableMCPPerUserHeaderFlow{}).
		Where("mcp_per_user_header_flows.status = ? AND mcp_per_user_header_flows.expires_at > ?", "pending", time.Now())
	query = applyMCPSessionFilters(query, params, mcpSessionFilterTable{
		table:          "mcp_per_user_header_flows",
		authModeColumn: "flow_mode",
	})
	var flows []tables.TableMCPPerUserHeaderFlow
	if err := query.
		Preload("MCPClient", func(db *gorm.DB) *gorm.DB { return db.Select("client_id, name, per_user_discovery") }).
		Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_per_user_header_flows.created_at DESC").
		Find(&flows).Error; err != nil {
		return nil, fmt.Errorf("failed to list pending mcp per-user header flows: %w", err)
	}
	return flows, nil
}

// mcpSessionFilterTable carries the table-specific column names needed to
// build a generic filter chain. The auth-mode column is named differently
// on the credential tables ("auth_mode") and the pending-flow tables
// ("flow_mode"), but the value space is identical.
type mcpSessionFilterTable struct {
	table          string
	authModeColumn string // "auth_mode" or "flow_mode"
}

// applyMCPSessionFilters appends the shared MCP-sessions WHERE clauses and
// the search LEFT JOINs to a query. The search JOINs (config_mcp_clients,
// governance_virtual_keys) and the LIKE WHERE are emitted only when
// params.Search is non-empty; when absent the columns are never referenced
// and no JOIN is added. The join cardinality is 1:1 on FK columns, so
// Count is safe without DISTINCT.
func applyMCPSessionFilters(query *gorm.DB, params MCPSessionsFilterParams, t mcpSessionFilterTable) *gorm.DB {
	if len(params.Statuses) > 0 {
		query = query.Where(t.table+".status IN ?", params.Statuses)
	}
	if len(params.AuthModes) > 0 {
		query = query.Where(t.table+"."+t.authModeColumn+" IN ?", params.AuthModes)
	}
	if len(params.MCPClientIDs) > 0 {
		query = query.Where(t.table+".mcp_client_id IN ?", params.MCPClientIDs)
	}
	// The VK and user lists can be as large as the caller's directory, so each
	// travels as a single bound parameter instead of one per id.
	if len(params.VirtualKeyIDs) > 0 {
		query = query.Where(queryscope.InStrings(query, t.table+".virtual_key_id", params.VirtualKeyIDs))
	}
	if len(params.UserIDs) > 0 {
		query = query.Where(queryscope.InStrings(query, t.table+".user_id", params.UserIDs))
	}
	if params.Identity != "" {
		// Exact match against whichever identity column carries the value for this
		// row's mode. Parenthesized explicitly so the OR group ANDs cleanly with the
		// filters above — GORM does not wrap raw-string conditions in parentheses, so
		// without the parens the trailing ORs would escape the AND chain.
		query = query.Where(
			"("+t.table+".user_id = ? OR "+t.table+".virtual_key_id = ? OR "+t.table+".session_id = ?)",
			params.Identity, params.Identity, params.Identity,
		)
	}
	if params.Search != "" {
		needle := "%" + strings.ToLower(params.Search) + "%"
		query = query.
			Joins("LEFT JOIN config_mcp_clients ON config_mcp_clients.client_id = " + t.table + ".mcp_client_id").
			Joins("LEFT JOIN governance_virtual_keys ON governance_virtual_keys.id = " + t.table + ".virtual_key_id")
		whereClause := "LOWER(config_mcp_clients.name) LIKE ? OR LOWER(config_mcp_clients.client_id) LIKE ? OR LOWER(" + t.table + ".user_id) LIKE ? OR LOWER(" + t.table + ".session_id) LIKE ? OR LOWER(governance_virtual_keys.id) LIKE ? OR LOWER(governance_virtual_keys.name) LIKE ?"
		whereArgs := []any{needle, needle, needle, needle, needle, needle}
		if len(params.MatchedUserIDs) > 0 {
			// Every user matching the search can be resolved here (up to the
			// whole directory), so bind the list as one parameter.
			matchedClause, matchedArg := queryscope.InStrings(query, t.table+".user_id", params.MatchedUserIDs)
			whereClause += " OR " + matchedClause
			whereArgs = append(whereArgs, matchedArg)
		}
		query = query.Where(whereClause, whereArgs...)
	}
	return query
}

// DeleteExpiredMCPPerUserHeaderFlows hard-deletes pending flow rows whose
// ExpiresAt has passed. Status filter excludes already-completed rows
// (which the submit path deletes immediately anyway).
func (s *RDBConfigStore) DeleteExpiredMCPPerUserHeaderFlows(ctx context.Context) (int64, error) {
	result := s.DB().WithContext(ctx).
		Where("expires_at < ? AND status = ?", time.Now(), "pending").
		Delete(&tables.TableMCPPerUserHeaderFlow{})
	if result.Error != nil {
		return 0, fmt.Errorf("failed to delete expired mcp per-user header flows: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// ----- Per-user credential reconciliation -----
//
// The Reconcile* methods orphan/reactivate vk-keyed credentials whose MCP
// grant changed (allowlist edit, AllowByDefault toggle, VK delete).
// Pending flow rows whose MCP lost the grant are hard-deleted — they're
// transient in-flight attempts that can't complete without the grant.
//
// "Effective allowlist" for a VK = explicit rows in
// governance_virtual_key_mcp_configs ∪ MCPs allowed by default (column
// config_mcp_clients.allow_on_all_virtual_keys). Mirrors grantForVirtualKey in
// plugins/governance/store.go.
//
// Runtime lookups filter status='active', so orphaned rows are invisible
// until reactivation. 'needs_reauth' (OAuth) and 'needs_update' (headers)
// rows are left alone — their problem isn't grant state.
//
// Wrappers that maintain user-keyed credentials (rows keyed by user_id
// rather than virtual_key_id) layer on top of these methods.

// vkEffectiveMCPClientIDs returns the set of MCP client_ids the given VK
// can access — union of explicit per-VK allowlist and MCPs marked
// AllowByDefault=true.
func vkEffectiveMCPClientIDs(tx *gorm.DB, vkID string) ([]string, error) {
	var explicit []string
	if err := tx.Table("governance_virtual_key_mcp_configs vkmc").
		Distinct("mcp.client_id").
		Joins("JOIN config_mcp_clients mcp ON mcp.id = vkmc.mcp_client_id").
		Where("vkmc.virtual_key_id = ?", vkID).
		Pluck("mcp.client_id", &explicit).Error; err != nil {
		return nil, fmt.Errorf("read VK %s explicit allowlist: %w", vkID, err)
	}
	var implicit []string
	if err := tx.Table("config_mcp_clients").
		Where("allow_on_all_virtual_keys = ?", true).
		Pluck("client_id", &implicit).Error; err != nil {
		return nil, fmt.Errorf("read AllowByDefault MCPs: %w", err)
	}
	if len(implicit) == 0 {
		return explicit, nil
	}
	seen := make(map[string]struct{}, len(explicit)+len(implicit))
	out := make([]string, 0, len(explicit)+len(implicit))
	for _, id := range explicit {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range implicit {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// reconcileVKDirectTokensDB orphans/reactivates vk-keyed OAuth token rows
// against the VK's effective allowlist. Pure DB; runs inside the caller's
// transaction.
func reconcileVKDirectTokensDB(tx *gorm.DB, vkID string) error {
	allowedClientIDs, err := vkEffectiveMCPClientIDs(tx, vkID)
	if err != nil {
		return err
	}

	// Defense-in-depth: every other query in this file that touches these
	// tables filters on auth_mode/flow_mode (see GetByModeIdentity*,
	// UpsertCredential, ListPending* etc). Reconciliation matched on
	// virtual_key_id alone; align with the convention so a stray non-VK
	// row with virtual_key_id set can never be touched here.
	orphanQ := tx.Model(&tables.TableMCPOauthToken{}).
		Where("auth_mode = ? AND virtual_key_id = ? AND status = ?", string(schemas.MCPAuthModeVK), vkID, "active")
	if len(allowedClientIDs) > 0 {
		orphanQ = orphanQ.Where("mcp_client_id NOT IN ?", allowedClientIDs)
	}
	if err := orphanQ.Update("status", "orphaned").Error; err != nil {
		return fmt.Errorf("orphan vk-keyed tokens for vk %s: %w", vkID, err)
	}

	if len(allowedClientIDs) > 0 {
		if err := tx.Model(&tables.TableMCPOauthToken{}).
			Where("auth_mode = ? AND virtual_key_id = ? AND status = ? AND mcp_client_id IN ?", string(schemas.MCPAuthModeVK), vkID, "orphaned", allowedClientIDs).
			Update("status", "active").Error; err != nil {
			return fmt.Errorf("reactivate vk-keyed tokens for vk %s: %w", vkID, err)
		}
	}

	// Pending-only: an 'authorized' session means the upstream OAuth callback
	// already arrived and the code-for-token exchange is mid-flight; deleting
	// it would surface a confusing "session not found" error to the user.
	// Leave non-pending statuses ('authorized', 'failed', 'expired') alone —
	// the next sweep pass cleans up finished/expired rows, and any token the
	// in-flight exchange produces becomes immediately-orphaned (tidier than
	// a hard error).
	flowsQ := tx.Where("flow_mode = ? AND virtual_key_id = ? AND status = ?", string(schemas.MCPAuthModeVK), vkID, "pending")
	if len(allowedClientIDs) > 0 {
		flowsQ = flowsQ.Where("mcp_client_id NOT IN ?", allowedClientIDs)
	}
	if err := flowsQ.Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
		return fmt.Errorf("delete vk-keyed flow rows for vk %s: %w", vkID, err)
	}
	return nil
}

// reconcileVKDirectHeaderRowsDB is the headers counterpart of
// reconcileVKDirectTokensDB.
func reconcileVKDirectHeaderRowsDB(tx *gorm.DB, vkID string) error {
	allowedClientIDs, err := vkEffectiveMCPClientIDs(tx, vkID)
	if err != nil {
		return err
	}

	// Defense-in-depth: see reconcileVKDirectTokensDB above — filter on
	// auth_mode/flow_mode so non-VK rows with virtual_key_id set can
	// never be touched here.
	orphanQ := tx.Model(&tables.TableMCPPerUserHeaderCredential{}).
		Where("auth_mode = ? AND virtual_key_id = ? AND status = ?", string(schemas.MCPAuthModeVK), vkID, "active")
	if len(allowedClientIDs) > 0 {
		orphanQ = orphanQ.Where("mcp_client_id NOT IN ?", allowedClientIDs)
	}
	if err := orphanQ.Update("status", "orphaned").Error; err != nil {
		return fmt.Errorf("orphan vk-keyed header credentials for vk %s: %w", vkID, err)
	}

	if len(allowedClientIDs) > 0 {
		if err := tx.Model(&tables.TableMCPPerUserHeaderCredential{}).
			Where("auth_mode = ? AND virtual_key_id = ? AND status = ? AND mcp_client_id IN ?", string(schemas.MCPAuthModeVK), vkID, "orphaned", allowedClientIDs).
			Update("status", "active").Error; err != nil {
			return fmt.Errorf("reactivate vk-keyed header credentials for vk %s: %w", vkID, err)
		}
	}

	// Pending-only — same rationale as the OAuth flow delete above. Headers
	// flows complete by row-deletion, so 'completed' rows shouldn't normally
	// exist, but expired rows do and shouldn't be touched here either.
	flowsQ := tx.Where("flow_mode = ? AND virtual_key_id = ? AND status = ?", string(schemas.MCPAuthModeVK), vkID, "pending")
	if len(allowedClientIDs) > 0 {
		flowsQ = flowsQ.Where("mcp_client_id NOT IN ?", allowedClientIDs)
	}
	if err := flowsQ.Delete(&tables.TableMCPPerUserHeaderFlow{}).Error; err != nil {
		return fmt.Errorf("delete vk-keyed header flow rows for vk %s: %w", vkID, err)
	}
	return nil
}

// readVKsHoldingOauthCredsForMCP returns the distinct virtual_key_ids
// with an active or pending OAuth row (token or flow) for the given
// MCP client. Used by ReconcileOauthAfterMCPChange to know which VKs
// need re-evaluation. The token-side query reads mcp_oauth_tokens (not
// oauth_user_tokens — that table no longer takes writes) and is scoped to
// auth_mode='vk' as defense-in-depth: a shared row can never carry a
// virtual_key_id, but the filter keeps that true by construction. The
// flow-side query reads mcp_oauth_flows (not oauth_user_sessions — that
// table no longer takes writes) with the same flow_mode='vk' defense-in-depth
// filter: an admin-mode flow row never populates virtual_key_id either, so
// this can't match one by construction, but the filter keeps that true
// rather than relying on the column always being empty by coincidence.
func readVKsHoldingOauthCredsForMCP(tx *gorm.DB, mcpClientID string) ([]string, error) {
	var vkIDs []string
	if err := tx.Raw(`
		SELECT DISTINCT virtual_key_id FROM mcp_oauth_tokens
		WHERE mcp_client_id = ? AND auth_mode = 'vk' AND virtual_key_id IS NOT NULL AND virtual_key_id <> ''
		UNION
		SELECT DISTINCT virtual_key_id FROM mcp_oauth_flows
		WHERE mcp_client_id = ? AND flow_mode = 'vk' AND virtual_key_id IS NOT NULL AND virtual_key_id <> ''
	`, mcpClientID, mcpClientID).Scan(&vkIDs).Error; err != nil {
		return nil, fmt.Errorf("read VK owners of OAuth creds for mcp %s: %w", mcpClientID, err)
	}
	return vkIDs, nil
}

// readVKsHoldingHeaderCredsForMCP is the headers counterpart of
// readVKsHoldingOauthCredsForMCP.
func readVKsHoldingHeaderCredsForMCP(tx *gorm.DB, mcpClientID string) ([]string, error) {
	var vkIDs []string
	if err := tx.Raw(`
		SELECT DISTINCT virtual_key_id FROM mcp_per_user_header_credentials
		WHERE mcp_client_id = ? AND virtual_key_id IS NOT NULL AND virtual_key_id <> ''
		UNION
		SELECT DISTINCT virtual_key_id FROM mcp_per_user_header_flows
		WHERE mcp_client_id = ? AND virtual_key_id IS NOT NULL AND virtual_key_id <> ''
	`, mcpClientID, mcpClientID).Scan(&vkIDs).Error; err != nil {
		return nil, fmt.Errorf("read VK owners of header creds for mcp %s: %w", mcpClientID, err)
	}
	return vkIDs, nil
}

// ReconcileOauthAfterVKChange orphans/reactivates vk-keyed OAuth rows
// against the VK's current effective allowlist. Called whenever a VK's
// MCP grants might have changed (AP propagation, direct dashboard edit,
// SCIM auto-assign).
func (s *RDBConfigStore) ReconcileOauthAfterVKChange(ctx context.Context, vkID string) error {
	if vkID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return reconcileVKDirectTokensDB(tx, vkID)
	})
}

// ReconcileMCPHeadersAfterVKChange is the headers counterpart of
// ReconcileOauthAfterVKChange.
func (s *RDBConfigStore) ReconcileMCPHeadersAfterVKChange(ctx context.Context, vkID string) error {
	if vkID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return reconcileVKDirectHeaderRowsDB(tx, vkID)
	})
}

// ReconcileOauthAfterMCPChange re-evaluates every VK that holds an OAuth
// credential for the given MCP. Called when an MCP edit mutates who can
// access it (vk_configs diff or AllowByDefault toggle).
//
// The effect is exactly reconcileVKDirectTokensDB run for each of those VKs, but
// as a fixed number of set-based statements instead of about five per VK.
func (s *RDBConfigStore) ReconcileOauthAfterMCPChange(ctx context.Context, mcpClientID string) error {
	if mcpClientID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		vkIDs, err := readVKsHoldingOauthCredsForMCP(tx, mcpClientID)
		if err != nil {
			return err
		}
		return reconcileVKCredentialsSetBased(tx, vkIDs, &tables.TableMCPOauthToken{}, "mcp_oauth_tokens", &tables.TableMCPOauthFlow{}, "mcp_oauth_flows")
	})
}

// ReconcileMCPHeadersAfterMCPChange is the headers counterpart of
// ReconcileOauthAfterMCPChange.
func (s *RDBConfigStore) ReconcileMCPHeadersAfterMCPChange(ctx context.Context, mcpClientID string) error {
	if mcpClientID == "" {
		return nil
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		vkIDs, err := readVKsHoldingHeaderCredsForMCP(tx, mcpClientID)
		if err != nil {
			return err
		}
		return reconcileVKCredentialsSetBased(tx, vkIDs, &tables.TableMCPPerUserHeaderCredential{}, "mcp_per_user_header_credentials",
			&tables.TableMCPPerUserHeaderFlow{}, "mcp_per_user_header_flows")
	})
}

// vkAllowsCredentialClientSQL is true when the credential row's MCP client is on
// its VK's effective allowlist, the set vkEffectiveMCPClientIDs returns: an
// explicit governance_virtual_key_mcp_configs grant, or a client allowed on all
// virtual keys. %[1]s is the credential table; the one bind is true.
const vkAllowsCredentialClientSQL = `(EXISTS (SELECT 1 FROM governance_virtual_key_mcp_configs vkmc
		JOIN config_mcp_clients mcp ON mcp.id = vkmc.mcp_client_id
		WHERE vkmc.virtual_key_id = %[1]s.virtual_key_id AND mcp.client_id = %[1]s.mcp_client_id)
	OR EXISTS (SELECT 1 FROM config_mcp_clients mcp
		WHERE mcp.allow_on_all_virtual_keys = ? AND mcp.client_id = %[1]s.mcp_client_id))`

// vkDisallowsCredentialClientSQL is the orphan/delete condition of the per-VK
// reconcile. The per-VK code filtered with "mcp_client_id NOT IN (allowlist)" and
// dropped the filter entirely for an empty allowlist, so a NULL client id is
// matched only when the VK has no allowed client at all (NOT IN is unknown for
// NULL). %[1]s is the credential table; the two binds are true.
const vkDisallowsCredentialClientSQL = `(NOT ` + vkAllowsCredentialClientSQL + `
	AND (%[1]s.mcp_client_id IS NOT NULL
		OR NOT (EXISTS (SELECT 1 FROM governance_virtual_key_mcp_configs vkmc
				JOIN config_mcp_clients mcp ON mcp.id = vkmc.mcp_client_id
				WHERE vkmc.virtual_key_id = %[1]s.virtual_key_id)
			OR EXISTS (SELECT 1 FROM config_mcp_clients mcp WHERE mcp.allow_on_all_virtual_keys = ?))))`

// reconcileVKCredentialsSetBased applies reconcileVKDirectTokensDB /
// reconcileVKDirectHeaderRowsDB to every VK in vkIDs at once: vk-mode active
// credentials whose client left the VK's allowlist become 'orphaned', orphaned
// ones whose client is back become 'active', and pending vk-mode flows for
// disallowed clients are deleted. Each step only touches rows of VKs in vkIDs,
// and rows of different VKs never interact, so running each step for all VKs
// in turn leaves the same final state as the per-VK loop. On Postgres the rows are
// first locked active-then-orphaned, each in (virtual_key_id, id) order, matching
// the status order the per-VK path locks in so concurrent reconciles cannot deadlock.
func reconcileVKCredentialsSetBased(tx *gorm.DB, vkIDs []string, credModel any, credTable string, flowModel any, flowTable string) error {
	if len(vkIDs) == 0 {
		return nil
	}
	vkClause, vkArg := queryscope.InStrings(tx, credTable+".virtual_key_id", vkIDs)
	flowVKClause, flowVKArg := queryscope.InStrings(tx, flowTable+".virtual_key_id", vkIDs)
	vkMode := string(schemas.MCPAuthModeVK)

	if tx.Dialector.Name() == "postgres" {
		// Active rows first, then orphaned ones: the order the per-VK path takes
		// them in (orphan step, then reactivate step). Locking both statuses in one
		// (virtual_key_id, id) pass would interleave them and deadlock against a
		// concurrent per-VK reconcile holding an active row while wanting an
		// orphaned one this pass already holds.
		for _, status := range []string{"active", "orphaned"} {
			var lockedIDs []string
			if err := dbForUpdate(tx).Model(credModel).
				Where(credTable+".auth_mode = ? AND "+credTable+".status = ? AND "+vkClause, vkMode, status, vkArg).
				Order(credTable+".virtual_key_id, "+credTable+".id").
				Pluck(credTable+".id", &lockedIDs).Error; err != nil {
				return fmt.Errorf("lock %s vk-keyed rows in %s: %w", status, credTable, err)
			}
		}
	}

	if err := tx.Model(credModel).
		Where(credTable+".auth_mode = ? AND "+credTable+".status = ? AND "+vkClause, vkMode, "active", vkArg).
		Where(fmt.Sprintf(vkDisallowsCredentialClientSQL, credTable), true, true).
		Update("status", "orphaned").Error; err != nil {
		return fmt.Errorf("orphan vk-keyed rows in %s: %w", credTable, err)
	}
	if err := tx.Model(credModel).
		Where(credTable+".auth_mode = ? AND "+credTable+".status = ? AND "+vkClause, vkMode, "orphaned", vkArg).
		Where(fmt.Sprintf(vkAllowsCredentialClientSQL, credTable), true).
		Update("status", "active").Error; err != nil {
		return fmt.Errorf("reactivate vk-keyed rows in %s: %w", credTable, err)
	}
	// Pending-only, as in reconcileVKDirectTokensDB: an 'authorized' flow is mid
	// token exchange and must not vanish under it.
	if err := tx.
		Where(flowTable+".flow_mode = ? AND "+flowTable+".status = ? AND "+flowVKClause, vkMode, "pending", flowVKArg).
		Where(fmt.Sprintf(vkDisallowsCredentialClientSQL, flowTable), true, true).
		Delete(flowModel).Error; err != nil {
		return fmt.Errorf("delete vk-keyed flow rows in %s: %w", flowTable, err)
	}
	return nil
}

// GetOAuth2SigningKey returns the signing key, creating and persisting a new
// RS2048 keypair if none exists yet.
func (s *RDBConfigStore) GetOAuth2SigningKey(ctx context.Context) (*tables.OAuth2SigningKey, error) {
	key, err := s.loadOAuth2SigningKey(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// No key persisted yet — generate and store one atomically.
			return s.createOAuth2SigningKey(ctx)
		}
		return nil, err
	}
	return key, nil
}

// loadOAuth2SigningKey reads and decrypts the persisted signing key. It returns
// ErrNotFound when no key has been generated yet.
func (s *RDBConfigStore) loadOAuth2SigningKey(ctx context.Context) (*tables.OAuth2SigningKey, error) {
	row, err := s.GetConfig(ctx, tables.GovernanceConfigKeyOAuth2SigningKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get oauth2 signing key: %w", err)
	}
	if row == nil || row.Value == "" {
		return nil, ErrNotFound
	}
	var key tables.OAuth2SigningKey
	if err := json.Unmarshal([]byte(row.Value), &key); err != nil {
		return nil, fmt.Errorf("unmarshal oauth2 signing key: %w", err)
	}
	// Decrypt off the stored marker, not the live encrypt.IsEnabled() flag, so a
	// key persisted while encryption was disabled is not mangled once encryption
	// is later turned on (mirrors the AfterFind hooks on secret-bearing tables).
	if err := key.Decrypt(); err != nil {
		return nil, err
	}
	return &key, nil
}

func (s *RDBConfigStore) createOAuth2SigningKey(ctx context.Context) (*tables.OAuth2SigningKey, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate RSA key: %w", err)
	}

	privBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal RSA private key: %w", err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privBytes}))

	pubBytes, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal RSA public key: %w", err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes}))

	key := &tables.OAuth2SigningKey{
		KID:           uuid.New().String(),
		PrivateKeyPEM: privPEM,
		PublicKeyPEM:  pubPEM,
	}

	// Encrypt the private key in place and stamp EncryptionStatus before storage
	// (mirrors the BeforeSave hooks on secret-bearing tables).
	if err := key.Encrypt(); err != nil {
		return nil, err
	}

	data, err := json.Marshal(key)
	if err != nil {
		return nil, fmt.Errorf("marshal oauth2 signing key: %w", err)
	}

	// Persist atomically with INSERT ... ON CONFLICT DO NOTHING so concurrent
	// first-use callers cannot last-writer-wins different keypairs. If the row
	// already exists (RowsAffected == 0), another caller won the race — reload
	// and return the persisted key so every caller agrees on a single keypair.
	res := s.DB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoNothing: true,
	}).Create(&tables.TableGovernanceConfig{
		Key:   tables.GovernanceConfigKeyOAuth2SigningKey,
		Value: string(data),
	})
	if res.Error != nil {
		return nil, fmt.Errorf("persist oauth2 signing key: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return s.loadOAuth2SigningKey(ctx)
	}

	// We won the insert — return with plaintext private key for immediate use.
	key.PrivateKeyPEM = privPEM
	return key, nil
}

// --- OAuth2 Clients (DCR) ---

// CreateOAuth2Client persists a new DCR registration.
func (s *RDBConfigStore) CreateOAuth2Client(ctx context.Context, client *tables.TableOAuth2Client) error {
	if err := s.DB().WithContext(ctx).Create(client).Error; err != nil {
		return fmt.Errorf("create oauth2 client: %w", err)
	}
	return nil
}

// GetOAuth2ClientByClientID returns the client with the given client_id, or nil
// if not found.
func (s *RDBConfigStore) GetOAuth2ClientByClientID(ctx context.Context, clientID string) (*tables.TableOAuth2Client, error) {
	var c tables.TableOAuth2Client
	err := s.DB().WithContext(ctx).Where("client_id = ?", clientID).First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 client: %w", err)
	}
	return &c, nil
}

// --- OAuth2 Authorize Requests ---

// CreateOAuth2AuthorizeRequest persists a new pending authorize request.
func (s *RDBConfigStore) CreateOAuth2AuthorizeRequest(ctx context.Context, req *tables.TableOAuth2AuthorizeRequest) error {
	if err := s.DB().WithContext(ctx).Create(req).Error; err != nil {
		return fmt.Errorf("create oauth2 authorize request: %w", err)
	}
	return nil
}

// GetOAuth2AuthorizeRequestByID returns the authorize request with the given ID.
func (s *RDBConfigStore) GetOAuth2AuthorizeRequestByID(ctx context.Context, id string) (*tables.TableOAuth2AuthorizeRequest, error) {
	var req tables.TableOAuth2AuthorizeRequest
	err := s.DB().WithContext(ctx).Where("id = ?", id).First(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 authorize request: %w", err)
	}
	return &req, nil
}

// GetOAuth2AuthorizeRequestByCodeHash finds the authorize request an auth code
// was minted for, while the code is consented or after it was exchanged. The
// token endpoint exchanges a consented code and treats an exchanged one as a
// replay, so a revoked code (never exchanged) is not returned.
func (s *RDBConfigStore) GetOAuth2AuthorizeRequestByCodeHash(ctx context.Context, codeHash string) (*tables.TableOAuth2AuthorizeRequest, error) {
	var req tables.TableOAuth2AuthorizeRequest
	err := s.DB().WithContext(ctx).
		Where("code_hash = ? AND status IN ?", codeHash, []tables.OAuth2AuthorizeRequestStatus{
			tables.OAuth2AuthorizeRequestStatusConsented,
			tables.OAuth2AuthorizeRequestStatusCodeIssued,
		}).
		First(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 authorize request by code hash: %w", err)
	}
	return &req, nil
}

// GetOAuth2AuthorizeRequestByDeviceCodeHash finds a device-grant authorize
// request by the hash of its device_code, whatever its status. Used by the
// device-grant token endpoint.
func (s *RDBConfigStore) GetOAuth2AuthorizeRequestByDeviceCodeHash(ctx context.Context, deviceCodeHash string) (*tables.TableOAuth2AuthorizeRequest, error) {
	var req tables.TableOAuth2AuthorizeRequest
	err := s.DB().WithContext(ctx).Where("device_code_hash = ?", deviceCodeHash).First(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 authorize request by device code hash: %w", err)
	}
	return &req, nil
}

// GetPendingOAuth2AuthorizeRequestByUserCodeHash finds the pending, unexpired
// device-grant authorize request for a user_code hash. Used by the device
// verification page to hand the user to the consent flow.
func (s *RDBConfigStore) GetPendingOAuth2AuthorizeRequestByUserCodeHash(ctx context.Context, userCodeHash string) (*tables.TableOAuth2AuthorizeRequest, error) {
	var req tables.TableOAuth2AuthorizeRequest
	err := s.DB().WithContext(ctx).
		Where("user_code_hash = ? AND status = ? AND expires_at > ?", userCodeHash, tables.OAuth2AuthorizeRequestStatusPending, time.Now()).
		First(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 authorize request by user code hash: %w", err)
	}
	return &req, nil
}

// ConsentOAuth2AuthorizeRequest atomically transitions a still-pending authorize
// request to consented, recording the minted code hash and resolved identity in
// a single conditional update. The status guard makes the transition idempotent
// under concurrency: a second consent for the same flow matches zero rows and
// returns ErrNotFound rather than overwriting the code hash the first one minted.
func (s *RDBConfigStore) ConsentOAuth2AuthorizeRequest(ctx context.Context, req *tables.TableOAuth2AuthorizeRequest) error {
	return consentOAuth2AuthorizeRequest(s.DB().WithContext(ctx), req)
}

// ConsentOAuth2AuthorizeRequestForVirtualKey records a virtual-key-mode consent only while the key
// row (req.BfSub) still has value. A row matches in the same two shapes findVirtualKeyByValue
// accepts as current: its value_hash is value's SHA-256, or it is a plaintext row not yet migrated
// (NULL or empty value_hash) whose value column equals value. It holds the subject lock that
// key rotation takes before it changes the value and revokes the key's codes, so a consent either
// commits before a rotation (which then revokes it) or reads the rotated value and is refused with
// ErrVirtualKeyValueChanged, leaving the request pending. A request that is no longer pending
// returns ErrNotFound, as in ConsentOAuth2AuthorizeRequest.
func (s *RDBConfigStore) ConsentOAuth2AuthorizeRequestForVirtualKey(ctx context.Context, req *tables.TableOAuth2AuthorizeRequest, value string) error {
	valueHash := encrypt.HashSHA256(value)
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOAuth2Subject(tx, req.BfMode, req.BfSub); err != nil {
			return fmt.Errorf("lock oauth2 subject: %w", err)
		}
		var current int64
		if err := tx.Model(&tables.TableVirtualKey{}).
			Where("id = ?", req.BfSub).
			Where(tx.Where("value_hash = ?", valueHash).
				Or(tx.Where("(value_hash IS NULL OR value_hash = '')").Where(plaintextRowPredicate).Where("value = ?", value))).
			Count(&current).Error; err != nil {
			return fmt.Errorf("check virtual key value: %w", err)
		}
		if current == 0 {
			return ErrVirtualKeyValueChanged
		}
		return consentOAuth2AuthorizeRequest(tx, req)
	})
}

// consentOAuth2AuthorizeRequest is the conditional pending-to-consented update on db.
func consentOAuth2AuthorizeRequest(db *gorm.DB, req *tables.TableOAuth2AuthorizeRequest) error {
	result := db.Model(&tables.TableOAuth2AuthorizeRequest{}).
		Where("id = ? AND status = ?", req.ID, tables.OAuth2AuthorizeRequestStatusPending).
		Updates(map[string]any{
			"status":     tables.OAuth2AuthorizeRequestStatusConsented,
			"code_hash":  req.CodeHash,
			"bf_mode":    req.BfMode,
			"bf_sub":     req.BfSub,
			"updated_at": req.UpdatedAt,
		})
	if result.Error != nil {
		return fmt.Errorf("consent authorize request: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DenyOAuth2AuthorizeRequest atomically transitions a still-pending authorize
// request to revoked, for a sign-in the person on the consent page refused. The
// status guard keeps it from undoing a consent that won a race: a request that
// is no longer pending matches zero rows and returns ErrNotFound.
func (s *RDBConfigStore) DenyOAuth2AuthorizeRequest(ctx context.Context, id string) error {
	result := s.DB().WithContext(ctx).Model(&tables.TableOAuth2AuthorizeRequest{}).
		Where("id = ? AND status = ?", id, tables.OAuth2AuthorizeRequestStatusPending).
		Updates(map[string]any{
			"status":     tables.OAuth2AuthorizeRequestStatusRevoked,
			"updated_at": time.Now(),
		})
	if result.Error != nil {
		return fmt.Errorf("deny authorize request: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// SweepExpiredOAuth2AuthorizeRequests deletes pending/consented requests past
// their TTL. Safe to call periodically.
func (s *RDBConfigStore) SweepExpiredOAuth2AuthorizeRequests(ctx context.Context) error {
	return s.DB().WithContext(ctx).
		Where("expires_at < ? AND status != ?", time.Now(), tables.OAuth2AuthorizeRequestStatusCodeIssued).
		Delete(&tables.TableOAuth2AuthorizeRequest{}).Error
}

// --- OAuth2 Refresh Tokens ---

// GetOAuth2RefreshTokenByHash returns the refresh token row for the given hash.
func (s *RDBConfigStore) GetOAuth2RefreshTokenByHash(ctx context.Context, hash string) (*tables.TableOAuth2RefreshToken, error) {
	var rt tables.TableOAuth2RefreshToken
	err := s.DB().WithContext(ctx).Where("token_hash = ? AND revoked_at IS NULL", hash).First(&rt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 refresh token: %w", err)
	}
	return &rt, nil
}

// ConsumeOAuth2AuthorizeRequest atomically marks the authorize request as
// code_issued and creates the refresh token in a single transaction.
// If either operation fails the transaction is rolled back — the authorize
// request stays in "consented" state and the client can retry the token exchange.
func (s *RDBConfigStore) ConsumeOAuth2AuthorizeRequest(ctx context.Context, requestID string, rt *tables.TableOAuth2RefreshToken) error {
	now := time.Now()
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOAuth2Subject(tx, rt.BfMode, rt.BfSub); err != nil {
			return fmt.Errorf("lock oauth2 subject: %w", err)
		}
		// Conditional update guards single-use: only a still-consented, unexpired
		// request transitions. A zero-row result means the code was already
		// consumed, expired, or never consented — reject before minting a token so
		// a racing second exchange can't double-spend one authorization code.
		result := tx.Model(&tables.TableOAuth2AuthorizeRequest{}).
			Where("id = ? AND status = ? AND expires_at > ?", requestID, tables.OAuth2AuthorizeRequestStatusConsented, now).
			Updates(map[string]any{
				"status":     tables.OAuth2AuthorizeRequestStatusCodeIssued,
				"updated_at": now,
			})
		if result.Error != nil {
			return fmt.Errorf("consume authorize request: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		if err := tx.Create(rt).Error; err != nil {
			return fmt.Errorf("create refresh token: %w", err)
		}
		return nil
	})
}

// RotateOAuth2RefreshToken atomically revokes the old refresh token and creates
// the new one in a single transaction. If either operation fails the transaction
// is rolled back — the old token stays active and the client can retry the refresh.
func (s *RDBConfigStore) RotateOAuth2RefreshToken(ctx context.Context, oldID string, newRT *tables.TableOAuth2RefreshToken) error {
	now := time.Now()
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOAuth2Subject(tx, newRT.BfMode, newRT.BfSub); err != nil {
			return fmt.Errorf("lock oauth2 subject: %w", err)
		}
		// Only an active (not-yet-revoked) token may be rotated. A zero-row result
		// means the token was already revoked — either by a concurrent rotation or
		// as a replay — so reject before minting a replacement.
		result := tx.Model(&tables.TableOAuth2RefreshToken{}).
			Where("id = ? AND revoked_at IS NULL", oldID).
			Update("revoked_at", &now)
		if result.Error != nil {
			return fmt.Errorf("revoke old refresh token: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		if err := tx.Create(newRT).Error; err != nil {
			return fmt.Errorf("create new refresh token: %w", err)
		}
		return nil
	})
}

// GetOAuth2RefreshTokenByHashAny returns a refresh token row including revoked
// ones. Used for stolen-token detection: if a revoked token is presented we can
// identify its family and revoke all descendants (RFC 9700 §2.2.2).
func (s *RDBConfigStore) GetOAuth2RefreshTokenByHashAny(ctx context.Context, hash string) (*tables.TableOAuth2RefreshToken, error) {
	var rt tables.TableOAuth2RefreshToken
	err := s.DB().WithContext(ctx).Where("token_hash = ?", hash).First(&rt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 refresh token (any): %w", err)
	}
	return &rt, nil
}

// RevokeOAuth2RefreshTokensByFamilyID revokes all active refresh tokens sharing
// the same family ID: on sign-out, and when a revoked token is re-presented,
// indicating the token family has been compromised (RFC 9700 §2.2.2). It reads
// the family's identity (bf_mode + bf_sub) from its own rows and holds that
// identity's subject lock, the one refresh rotation, code exchange and key
// rotation take, so a refresh racing the revocation cannot commit a token the
// revocation misses. Returns the number of rows revoked.
func (s *RDBConfigStore) RevokeOAuth2RefreshTokensByFamilyID(ctx context.Context, familyID string) (int64, error) {
	var revoked int64
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var subject tables.TableOAuth2RefreshToken
		err := tx.Select("bf_mode", "bf_sub").Where("family_id = ?", familyID).Limit(1).Find(&subject).Error
		if err != nil {
			return fmt.Errorf("read oauth2 token family: %w", err)
		}
		if subject.BfMode == "" && subject.BfSub == "" {
			return nil
		}
		if err := lockOAuth2Subject(tx, subject.BfMode, subject.BfSub); err != nil {
			return fmt.Errorf("lock oauth2 subject: %w", err)
		}
		result := tx.Model(&tables.TableOAuth2RefreshToken{}).
			Where("family_id = ? AND revoked_at IS NULL", familyID).
			Update("revoked_at", time.Now())
		revoked = result.RowsAffected
		return result.Error
	})
	return revoked, err
}

// OAuth2RefreshTokenFamilyActive reports whether the grant family still has a
// refresh token that is not revoked. A family with no rows at all has ended.
// It is one indexed read on family_id.
func (s *RDBConfigStore) OAuth2RefreshTokenFamilyActive(ctx context.Context, familyID string) (bool, error) {
	var ids []string
	err := s.DB().WithContext(ctx).Model(&tables.TableOAuth2RefreshToken{}).
		Where("family_id = ? AND revoked_at IS NULL", familyID).
		Limit(1).Pluck("id", &ids).Error
	if err != nil {
		return false, fmt.Errorf("check oauth2 token family: %w", err)
	}
	return len(ids) > 0, nil
}

// RevokeOAuth2RefreshTokensByMode revokes all active refresh tokens for a given
// bf_mode — a bulk-revoke utility for invalidating every grant of one identity
// type (vk, user, or session).
func (s *RDBConfigStore) RevokeOAuth2RefreshTokensByMode(ctx context.Context, bfMode string) error {
	now := time.Now()
	return s.DB().WithContext(ctx).
		Model(&tables.TableOAuth2RefreshToken{}).
		Where("bf_mode = ? AND revoked_at IS NULL", bfMode).
		Update("revoked_at", &now).Error
}

// lockOAuth2Subject serializes, for the rest of the transaction, every write that revokes or mints
// refresh tokens for one identity (bf_mode + bf_sub): grant revocation, refresh rotation and code
// exchange. On Postgres each statement reads its own snapshot, so without it a refresh that inserts
// its replacement while revocation waits on the old token's row lock commits a token revocation's
// UPDATE cannot see. Postgres takes a transaction-scoped advisory lock on the identity; SQLite
// already serializes writers.
func lockOAuth2Subject(tx *gorm.DB, bfMode, bfSub string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "oauth2-subject:"+bfMode+":"+bfSub).Error
}

// RevokeOAuth2GrantsBySubject revokes every grant bound to one identity (bf_mode +
// bf_sub) in a single transaction. Consented authorization codes that were never
// exchanged move to the terminal revoked status, which the code exchange and the
// consent step both refuse; then active refresh tokens are marked revoked. Codes go
// first so an exchange that commits while this runs either finds its code already
// revoked or creates a token the second statement still sees. Rotating a virtual
// key uses it so nothing minted with the retired value, redeemed or not, outlives
// that value. Rows are kept, never deleted, so stolen-token replay detection keeps
// working. Pass tx to run inside a caller's transaction. Returns the number of refresh tokens revoked.
func (s *RDBConfigStore) RevokeOAuth2GrantsBySubject(ctx context.Context, bfMode, bfSub string, tx ...*gorm.DB) (int64, error) {
	if len(tx) == 0 {
		var revoked int64
		err := s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			var err error
			revoked, err = s.RevokeOAuth2GrantsBySubject(ctx, bfMode, bfSub, transaction)
			return err
		})
		return revoked, err
	}
	db := tx[0].WithContext(ctx)
	if err := lockOAuth2Subject(db, bfMode, bfSub); err != nil {
		return 0, fmt.Errorf("lock oauth2 subject: %w", err)
	}
	now := time.Now()
	if err := db.Model(&tables.TableOAuth2AuthorizeRequest{}).
		Where("bf_mode = ? AND bf_sub = ? AND status = ?", bfMode, bfSub, tables.OAuth2AuthorizeRequestStatusConsented).
		Updates(map[string]any{"status": tables.OAuth2AuthorizeRequestStatusRevoked, "updated_at": now}).Error; err != nil {
		return 0, fmt.Errorf("revoke oauth2 authorization codes: %w", err)
	}
	revoked := db.Model(&tables.TableOAuth2RefreshToken{}).
		Where("bf_mode = ? AND bf_sub = ? AND revoked_at IS NULL", bfMode, bfSub).
		Update("revoked_at", &now)
	if revoked.Error != nil {
		return 0, fmt.Errorf("revoke oauth2 refresh tokens: %w", revoked.Error)
	}
	return revoked.RowsAffected, nil
}

// SweepOAuth2RefreshTokens deletes revoked refresh tokens older than the given
// duration. Active tokens are never swept — only revoked ones that are past
// their retention window.
func (s *RDBConfigStore) SweepOAuth2RefreshTokens(ctx context.Context, revokedOlderThan time.Duration) (int64, error) {
	// A non-positive retention would put the cutoff at (or after) now, deleting
	// nearly every revoked token — including the rows kept for stolen-token replay
	// detection. Treat it as "don't sweep" rather than wiping the retention window.
	if revokedOlderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-revokedOlderThan)
	result := s.DB().WithContext(ctx).
		Where("revoked_at IS NOT NULL AND revoked_at < ?", cutoff).
		Delete(&tables.TableOAuth2RefreshToken{})
	return result.RowsAffected, result.Error
}

// SweepOrphanedOAuth2Clients deletes dynamically-registered clients that no
// longer back any refresh token and were registered before the grace cutoff.
//
// Clients are minted per OAuth flow via Dynamic Client Registration, so they
// accumulate unbounded without this. A client is safe to drop once it owns no
// refresh token rows at all: either it never completed a flow (abandoned
// registration) or every grant it issued has since been revoked and aged out.
// This must run after the revoked-token sweep so a client whose tokens are
// still within their retention window — and thus still needed for refresh-token
// reuse detection — keeps its rows and is not collected prematurely.
//
// The grace cutoff protects a client mid-handshake (authorization code issued
// but not yet exchanged for tokens), which legitimately owns no tokens yet;
// registeredOlderThan must exceed the authorization code TTL.
func (s *RDBConfigStore) SweepOrphanedOAuth2Clients(ctx context.Context, registeredOlderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-registeredOlderThan)
	result := s.DB().WithContext(ctx).
		Where("created_at < ? AND NOT EXISTS (?)", cutoff,
			s.DB().Model(&tables.TableOAuth2RefreshToken{}).
				Select("1").
				Where("oauth2_refresh_tokens.client_id = oauth2_clients.client_id")).
		Delete(&tables.TableOAuth2Client{})
	return result.RowsAffected, result.Error
}

// OAuth2SessionRow is the wire shape for a single downstream grant in the
// Connected Clients list.
type OAuth2SessionRow struct {
	ID           string     `json:"id"`
	ClientID     string     `json:"client_id"`
	ClientName   string     `json:"client_name,omitempty"`
	BfMode       string     `json:"bf_mode"`
	BfSub        string     `json:"bf_sub"`
	BfSubDisplay string     `json:"bf_sub_display,omitempty"` // human-readable: VK name for vk mode
	Scope        string     `json:"scope"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at,omitempty"`
}

// ListOAuth2Sessions returns a page of active (non-revoked) refresh token rows,
// joined with their client names from oauth2_clients and VK names from
// governance_virtual_keys for vk-mode grants. Filtering (search + mode) and
// pagination (limit/offset) are pushed to SQL; the second return value is the
// total count matching the filters before the page slice. Uses ScopedDB so
// callers can inject row-visibility predicates via the context.
func (s *RDBConfigStore) ListOAuth2Sessions(ctx context.Context, params OAuth2SessionsQueryParams) ([]OAuth2SessionRow, int64, error) {
	// base carries the joins + filters shared by the count and the page query.
	// Session() forks it so Count and Find don't pollute each other's statement.
	base := s.ScopedDB(ctx).
		Table("oauth2_refresh_tokens rt").
		Joins("LEFT JOIN oauth2_clients c ON c.client_id = rt.client_id").
		Joins("LEFT JOIN governance_virtual_keys vk ON vk.id = rt.bf_sub AND rt.bf_mode = 'vk'").
		Where("rt.revoked_at IS NULL")

	if search := strings.TrimSpace(params.Search); search != "" {
		like := "%" + strings.ToLower(search) + "%"
		// Match the columns the UI renders: client name/id, the bound identity
		// (bf_sub), and the joined VK name shown as the display name for vk mode.
		base = base.Where(
			"LOWER(COALESCE(c.client_name, rt.client_display_name, '')) LIKE ? OR LOWER(rt.client_id) LIKE ? OR LOWER(rt.bf_sub) LIKE ? OR LOWER(COALESCE(vk.name, '')) LIKE ?",
			like, like, like, like,
		)
	}
	if len(params.Modes) > 0 {
		base = base.Where("rt.bf_mode IN ?", params.Modes)
	}
	if len(params.VirtualKeyIDs) > 0 || len(params.UserIDs) > 0 {
		// bf_sub has no dedicated identity column to scope by, so each set is
		// paired with its own bf_mode = '...' guard and the two groups OR
		// together — a row matches if it hits either scoped set. Parenthesized
		// explicitly so this OR group ANDs cleanly with the filters above.
		var clauses []string
		var args []any
		if len(params.VirtualKeyIDs) > 0 {
			clauses = append(clauses, "(rt.bf_mode = 'vk' AND rt.bf_sub IN ?)")
			args = append(args, params.VirtualKeyIDs)
		}
		if len(params.UserIDs) > 0 {
			clauses = append(clauses, "(rt.bf_mode = 'user' AND rt.bf_sub IN ?)")
			args = append(args, params.UserIDs)
		}
		base = base.Where(strings.Join(clauses, " OR "), args...)
	}

	var totalCount int64
	if err := base.Session(&gorm.Session{}).Count(&totalCount).Error; err != nil {
		return nil, 0, fmt.Errorf("count oauth2 sessions: %w", err)
	}

	rows := []struct {
		tables.TableOAuth2RefreshToken
		ClientName string `gorm:"column:client_name"`
		VKName     string `gorm:"column:vk_name"`
	}{}
	query := base.Session(&gorm.Session{}).
		// A metadata-document client has no client row; its grant carries the name it was consented under.
		Select("rt.*, COALESCE(c.client_name, rt.client_display_name) AS client_name, vk.name as vk_name").
		// id is the unique tiebreaker: created_at alone is not unique, and offset
		// paging over a non-unique sort lets same-timestamp rows shuffle between
		// pages (duplicated or skipped). id pins a deterministic order.
		Order("rt.created_at DESC").
		Order("rt.id DESC")
	if params.Limit > 0 {
		query = query.Limit(params.Limit)
	}
	if params.Offset > 0 {
		query = query.Offset(params.Offset)
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list oauth2 sessions: %w", err)
	}
	out := make([]OAuth2SessionRow, 0, len(rows))
	for _, r := range rows {
		row := OAuth2SessionRow{
			ID:         r.ID,
			ClientID:   r.ClientID,
			ClientName: r.ClientName,
			BfMode:     r.BfMode,
			BfSub:      r.BfSub,
			Scope:      r.Scope,
			CreatedAt:  r.CreatedAt,
			LastUsedAt: r.LastUsedAt,
		}
		// Populate human-readable display name for VK mode.
		if r.BfMode == "vk" && r.VKName != "" {
			row.BfSubDisplay = r.VKName
		}
		out = append(out, row)
	}
	return out, totalCount, nil
}

// RevokeOAuth2Session revokes a specific refresh token by ID (for use from the
// Connected Clients UI). Returns ErrNotFound when the ID does not exist.
func (s *RDBConfigStore) RevokeOAuth2Session(ctx context.Context, id string) error {
	now := time.Now()
	result := s.DB().WithContext(ctx).
		Model(&tables.TableOAuth2RefreshToken{}).
		Where("id = ? AND revoked_at IS NULL", id).
		Update("revoked_at", &now)
	if result.Error != nil {
		return fmt.Errorf("revoke oauth2 session: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// GetOAuth2SessionByID returns a single active refresh token row by ID.
// Uses ScopedDB so row-visibility predicates injected into the context apply.
// Returns ErrNotFound when the ID does not exist or is already revoked.
func (s *RDBConfigStore) GetOAuth2SessionByID(ctx context.Context, id string) (*tables.TableOAuth2RefreshToken, error) {
	var rt tables.TableOAuth2RefreshToken
	err := s.ScopedDB(ctx).Where("id = ? AND revoked_at IS NULL", id).First(&rt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get oauth2 session: %w", err)
	}
	return &rt, nil
}

// generateWebhookSecret returns a new signing secret in the Standard Webhooks
// format: "whsec_" + base64 of 32 random bytes.
func generateWebhookSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate webhook secret: %w", err)
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(buf), nil
}

// GetWebhookEndpoints returns all registered webhook endpoints.
func (s *RDBConfigStore) GetWebhookEndpoints(ctx context.Context) ([]tables.TableWebhookEndpoint, error) {
	var endpoints []tables.TableWebhookEndpoint
	if err := s.DB().WithContext(ctx).Order("created_at ASC").Find(&endpoints).Error; err != nil {
		return nil, err
	}
	return endpoints, nil
}

// GetWebhookEndpointsPaginated returns one page of webhook endpoints matching
// the given filters, along with the total match count for pagination.
func (s *RDBConfigStore) GetWebhookEndpointsPaginated(ctx context.Context, params WebhookEndpointsQueryParams) ([]tables.TableWebhookEndpoint, int64, error) {
	query := s.DB().WithContext(ctx).Model(&tables.TableWebhookEndpoint{})
	if params.Search != "" {
		// Escape LIKE metacharacters so a literal % or _ in the search matches
		// itself rather than acting as a wildcard.
		likeEscaper := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		needle := "%" + likeEscaper.Replace(strings.ToLower(params.Search)) + "%"
		// Raw OR conditions are parenthesized explicitly so they AND cleanly
		// with the other filters.
		query = query.Where(`(LOWER(name) LIKE ? ESCAPE '\' OR LOWER(url) LIKE ? ESCAPE '\')`, needle, needle)
	}
	if params.Disabled != nil {
		query = query.Where("disabled = ?", *params.Disabled)
	}
	if len(params.Events) > 0 {
		// Events are stored as a JSON string array; a quoted-substring match
		// selects endpoints subscribed to any of the requested events.
		conditions := make([]string, 0, len(params.Events))
		args := make([]any, 0, len(params.Events))
		for _, event := range params.Events {
			conditions = append(conditions, "events_json LIKE ?")
			args = append(args, `%"`+event+`"%`)
		}
		query = query.Where("("+strings.Join(conditions, " OR ")+")", args...)
	}

	var totalCount int64
	if err := query.Count(&totalCount).Error; err != nil {
		return nil, 0, err
	}

	var endpoints []tables.TableWebhookEndpoint
	if err := query.Order("created_at ASC, id ASC").Offset(params.Offset).Limit(params.Limit).Find(&endpoints).Error; err != nil {
		return nil, 0, err
	}
	return endpoints, totalCount, nil
}

// GetWebhookEndpointByID retrieves a webhook endpoint by its ID.
func (s *RDBConfigStore) GetWebhookEndpointByID(ctx context.Context, id string) (*tables.TableWebhookEndpoint, error) {
	var endpoint tables.TableWebhookEndpoint
	if err := s.DB().WithContext(ctx).Where("id = ?", id).First(&endpoint).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &endpoint, nil
}

// GetWebhookEndpointByName retrieves a webhook endpoint by its unique name.
func (s *RDBConfigStore) GetWebhookEndpointByName(ctx context.Context, name string) (*tables.TableWebhookEndpoint, error) {
	var endpoint tables.TableWebhookEndpoint
	if err := s.DB().WithContext(ctx).Where("name = ?", name).First(&endpoint).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &endpoint, nil
}

// CreateWebhookEndpoint persists a new webhook endpoint. Callers are expected
// to run endpoint.Validate() on user-supplied input first. When no signing
// secret is supplied one is generated server-side; in both cases
// endpoint.Secret holds the plaintext value after return so the caller can
// surface it exactly once — reads through the store return it encrypted-at-rest
// and API responses never include it.
func (s *RDBConfigStore) CreateWebhookEndpoint(ctx context.Context, endpoint *tables.TableWebhookEndpoint) error {
	if endpoint == nil {
		return fmt.Errorf("webhook endpoint cannot be nil")
	}
	if endpoint.ID == "" {
		endpoint.ID = uuid.NewString()
	}
	if endpoint.Secret != nil && endpoint.Secret.IsFromSecret() && endpoint.Secret.GetValue() == "" {
		// The admin API never accepts a secret (always server-generated); the
		// only caller-supplied secret is a config.json literal or env/vault
		// reference. A reference that resolved to nothing must never be
		// persisted — deliveries would sign with an empty key — so fail here
		// and let config load surface it as a warn-and-skip.
		return fmt.Errorf("webhook secret reference did not resolve to a value")
	}
	if endpoint.Secret == nil || endpoint.Secret.GetValue() == "" {
		secret, err := generateWebhookSecret()
		if err != nil {
			return err
		}
		endpoint.Secret = &schemas.SecretVar{Val: secret}
	}
	// BeforeSave encrypts Secret/HeadersJSON and stamps EncryptionStatus in
	// place. Persist a shallow copy so those mutations never land on the
	// caller's struct: the caller keeps the plaintext Secret to surface once,
	// and a failed create leaves nothing half-encrypted for a retry to
	// re-encrypt. Reference fields (Secret pointer, Headers map) are only ever
	// reassigned by the hook, never mutated through, so the shallow copy is safe.
	persist := *endpoint
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableWebhookEndpoint
		if err := tx.Where("name = ?", endpoint.Name).First(&existing).Error; err == nil {
			return fmt.Errorf("webhook endpoint with name %q %w", endpoint.Name, ErrAlreadyExists)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return s.parseGormError(tx.Create(&persist).Error)
	})
}

// UpdateWebhookEndpoint updates an endpoint's caller-editable fields. Callers
// are expected to run endpoint.Validate() on user-supplied input first.
// Signing secrets are never modified here — the secret is immutable after
// creation and rotates only through RotateWebhookEndpointSecret (the config
// hash excludes it, so a changed config.json secret is intentionally inert).
// Changing the URL resets the consecutive-failure counter; re-enabling a
// disabled endpoint does not — only a successful delivery clears the streak.
func (s *RDBConfigStore) UpdateWebhookEndpoint(ctx context.Context, endpoint *tables.TableWebhookEndpoint) error {
	if endpoint == nil {
		return fmt.Errorf("webhook endpoint cannot be nil")
	}
	return s.DB().Transaction(func(tx *gorm.DB) error {
		var existing tables.TableWebhookEndpoint
		if err := dbForUpdate(tx.WithContext(ctx)).Where("id = ?", endpoint.ID).First(&existing).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if endpoint.URL != existing.URL {
			existing.ConsecutiveFailures = 0
		}
		existing.Name = endpoint.Name
		existing.URL = endpoint.URL
		existing.Events = endpoint.Events
		existing.Headers = endpoint.Headers
		existing.IncludeResponse = endpoint.IncludeResponse
		existing.AllowPrivateNetwork = endpoint.AllowPrivateNetwork
		existing.Disabled = endpoint.Disabled
		existing.MaxRetries = endpoint.MaxRetries
		existing.RetryBackoffInitialSeconds = endpoint.RetryBackoffInitialSeconds
		existing.RetryBackoffMaxSeconds = endpoint.RetryBackoffMaxSeconds
		existing.AttemptTimeoutSeconds = endpoint.AttemptTimeoutSeconds
		existing.MaxResponsePayloadKBs = endpoint.MaxResponsePayloadKBs
		existing.MaxConcurrentDeliveries = endpoint.MaxConcurrentDeliveries
		existing.ConfigHash = endpoint.ConfigHash
		return s.parseGormError(tx.WithContext(ctx).Save(&existing).Error)
	})
}

// DeleteWebhookEndpoint removes a webhook endpoint by ID.
func (s *RDBConfigStore) DeleteWebhookEndpoint(ctx context.Context, id string) error {
	result := s.DB().WithContext(ctx).Where("id = ?", id).Delete(&tables.TableWebhookEndpoint{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateWebhookEndpointSecret replaces the endpoint's signing secret with a
// freshly generated one, effective immediately — deliveries attempted after
// the rotation sign only with the new secret. The returned endpoint carries
// the new secret in plaintext so the caller can surface it exactly once.
func (s *RDBConfigStore) RotateWebhookEndpointSecret(ctx context.Context, id string) (*tables.TableWebhookEndpoint, error) {
	newSecret, err := generateWebhookSecret()
	if err != nil {
		return nil, err
	}
	var rotated tables.TableWebhookEndpoint
	err = s.DB().Transaction(func(tx *gorm.DB) error {
		if err := dbForUpdate(tx.WithContext(ctx)).Where("id = ?", id).First(&rotated).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		rotated.Secret = &schemas.SecretVar{Val: newSecret}
		return s.parseGormError(tx.WithContext(ctx).Save(&rotated).Error)
	})
	if err != nil {
		return nil, err
	}
	rotated.Secret = &schemas.SecretVar{Val: newSecret}
	return &rotated, nil
}

// RecordWebhookEndpointSuccess resets the endpoint's consecutive-failure
// streak after a successful delivery. Operational counters are written with
// atomic column updates — delivery workers on several nodes may record
// results for the same endpoint concurrently — and bypass the save hooks so
// they never touch the endpoint's config fields or updated_at.
func (s *RDBConfigStore) RecordWebhookEndpointSuccess(ctx context.Context, id string) error {
	res := s.DB().WithContext(ctx).
		Model(&tables.TableWebhookEndpoint{}).
		Where("id = ?", id).
		UpdateColumns(map[string]any{
			"consecutive_failures": 0,
			"last_success_at":      time.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordWebhookEndpointFailure increments the endpoint's consecutive-failure
// streak and returns the post-increment value so the caller can apply its
// auto-disable threshold. The increment is a single SQL expression — never a
// read-modify-write — so concurrent recorders cannot lose updates; the
// read-back inside the transaction observes this recorder's own increment.
func (s *RDBConfigStore) RecordWebhookEndpointFailure(ctx context.Context, id string) (int, error) {
	var failures int
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&tables.TableWebhookEndpoint{}).
			Where("id = ?", id).
			UpdateColumns(map[string]any{
				"consecutive_failures": gorm.Expr("consecutive_failures + 1"),
				"last_failure_at":      time.Now(),
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		var row struct{ ConsecutiveFailures int }
		if err := tx.Model(&tables.TableWebhookEndpoint{}).
			Select("consecutive_failures").
			Where("id = ?", id).
			Scan(&row).Error; err != nil {
			return err
		}
		failures = row.ConsecutiveFailures
		return nil
	})
	if err != nil {
		return 0, err
	}
	return failures, nil
}

// CreateWebhookJob inserts a new delivery job into the webhook work queue.
// The caller supplies the id: it doubles as the delivery's `webhook-id`
// header and must stay stable across attempts and redeliveries, so receivers
// can deduplicate. A zero NextAttemptAt means due immediately.
func (s *RDBConfigStore) CreateWebhookJob(ctx context.Context, job *tables.TableWebhookJob) error {
	if job == nil {
		return fmt.Errorf("webhook job cannot be nil")
	}
	if job.ID == "" {
		return fmt.Errorf("webhook job id is required")
	}
	if job.EndpointID == "" {
		return fmt.Errorf("webhook job endpoint id is required")
	}
	if job.AsyncJobID == "" {
		return fmt.Errorf("webhook job async job id is required")
	}
	if !job.Event.IsValid() {
		return fmt.Errorf("unknown webhook event %q", job.Event)
	}
	// A new job must enter the queue in the initial, unclaimed state: a nonzero
	// attempt count or a pre-set claim would let it start already hidden behind
	// a lease, invisible to every worker until the phantom lease expired.
	if job.AttemptCount != 0 || job.ClaimedBy != "" || job.ClaimedUntil != nil {
		return fmt.Errorf("new webhook job must be unattempted and unclaimed")
	}
	// Queue timestamps are normalized to UTC: SQLite compares datetimes as
	// strings, so mixed offsets break the due and lease predicates.
	now := time.Now().UTC()
	if job.NextAttemptAt.IsZero() {
		job.NextAttemptAt = now
	} else {
		job.NextAttemptAt = job.NextAttemptAt.UTC()
	}
	job.CreatedAt = now
	return s.parseGormError(s.DB().WithContext(ctx).Create(job).Error)
}

// ListDueWebhookJobs returns up to limit jobs that are due for a delivery
// attempt: next_attempt_at has passed and no live claim lease is held.
// Ordered oldest-due-first; limit <= 0 means no limit. Every node lists and
// races to claim; the atomic ClaimWebhookJob decides the single winner per
// job, so listing needs no cross-node coordination.
func (s *RDBConfigStore) ListDueWebhookJobs(ctx context.Context, limit int) ([]tables.TableWebhookJob, error) {
	now := time.Now().UTC()
	query := s.DB().WithContext(ctx).
		Where("next_attempt_at <= ? AND (claimed_until IS NULL OR claimed_until < ?)", now, now).
		Order("next_attempt_at ASC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	var jobs []tables.TableWebhookJob
	if err := query.Find(&jobs).Error; err != nil {
		return nil, err
	}
	return jobs, nil
}

// ClaimWebhookJob atomically claims a due job for runnerID until leaseUntil.
// The conditional UPDATE re-checks the due predicate, so at most one
// concurrent claimer wins (RowsAffected == 1). A lease that expired without
// being released — its owner died mid-attempt — makes the row claimable
// again, which is also how delivery work is recovered after a restart.
func (s *RDBConfigStore) ClaimWebhookJob(ctx context.Context, id, runnerID string, leaseUntil time.Time) (bool, error) {
	now := time.Now().UTC()
	// The lease must expire strictly in the future: a past or present expiry
	// would win the claim yet leave the row immediately reclaimable, so a
	// second worker could seize a job this caller still believes it owns.
	leaseUntil = normalizeLeaseTime(leaseUntil)
	if !leaseUntil.After(now) {
		return false, fmt.Errorf("webhook job lease must expire in the future")
	}
	res := s.DB().WithContext(ctx).
		Model(&tables.TableWebhookJob{}).
		Where("id = ? AND next_attempt_at <= ? AND (claimed_until IS NULL OR claimed_until < ?)", id, now, now).
		Updates(map[string]any{
			"claimed_by":    runnerID,
			"claimed_until": leaseUntil,
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// normalizeLeaseTime is applied to claimed_until on every write and fence
// comparison: UTC (mixed offsets break SQLite's string datetime compares) and
// microsecond precision (Postgres truncates to microseconds, so an exact
// equality fence must not carry nanoseconds).
func normalizeLeaseTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

// RescheduleWebhookJob records a retryable failed attempt on a claimed job:
// it increments the attempt counter, sets the next due time, and releases
// the claim lease. Fenced on claimed_by plus the exact lease issued to this
// claim — runner identity alone cannot distinguish successive claims by the
// same runner (the single-node runner id is empty), while a reclaim always
// carries a later lease expiry, so a stale owner's mutation matches nothing.
func (s *RDBConfigStore) RescheduleWebhookJob(ctx context.Context, id, runnerID string, leaseUntil, nextAttemptAt time.Time) error {
	res := s.DB().WithContext(ctx).
		Model(&tables.TableWebhookJob{}).
		Where("id = ? AND claimed_by = ? AND claimed_until = ?", id, runnerID, normalizeLeaseTime(leaseUntil)).
		Updates(map[string]any{
			"attempt_count":   gorm.Expr("attempt_count + 1"),
			"next_attempt_at": nextAttemptAt.UTC(),
			"claimed_by":      "",
			"claimed_until":   nil,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("webhook job not found or no longer owned by caller")
	}
	return nil
}

// DeleteWebhookJob removes a job whose delivery reached a terminal outcome —
// queue rows only exist while a delivery is in flight. Fenced on claimed_by
// plus the exact lease issued to this claim (see RescheduleWebhookJob), so
// only the current claim holder can retire the job.
func (s *RDBConfigStore) DeleteWebhookJob(ctx context.Context, id, runnerID string, leaseUntil time.Time) error {
	res := s.DB().WithContext(ctx).
		Where("id = ? AND claimed_by = ? AND claimed_until = ?", id, runnerID, normalizeLeaseTime(leaseUntil)).
		Delete(&tables.TableWebhookJob{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("webhook job not found or no longer owned by caller")
	}
	return nil
}

// perUserDiscoveryScope narrows q to the one row for a (mode, identity, client)
// binding, constraining on auth_mode as well as the identity column so a row
// whose identity column was populated by a different mode's write path can
// never satisfy a lookup for a mode it does not belong to. Returns an error
// for a mode that has no identity column: a per-user-discovery client stores
// no admin credential and does no admin discovery, so there is no admin
// discovery to look up, and none is not an identity at all.
func perUserDiscoveryScope(q *gorm.DB, mode schemas.MCPAuthMode, identity, mcpClientID string) (*gorm.DB, error) {
	q = q.Where("mcp_client_id = ? AND auth_mode = ?", mcpClientID, string(mode))
	switch mode {
	case schemas.MCPAuthModeUser:
		return q.Where("user_id = ?", identity), nil
	case schemas.MCPAuthModeVK:
		return q.Where("virtual_key_id = ?", identity), nil
	}
	return nil, fmt.Errorf("auth mode %q carries no per-user discovery", mode)
}

// GetMCPPerUserDiscoveryBindings lists the user and virtual-key bindings that
// hold a discovery on one MCP client. Only the identity columns and the
// discovery hash are read, so the tool schemas are never loaded.
func (s *RDBConfigStore) GetMCPPerUserDiscoveryBindings(ctx context.Context, mcpClientID string) ([]tables.TableMCPPerUserDiscovery, error) {
	if strings.TrimSpace(mcpClientID) == "" {
		return nil, nil
	}
	var rows []tables.TableMCPPerUserDiscovery
	if err := s.DB().WithContext(ctx).
		Select("auth_mode", "user_id", "virtual_key_id", "mcp_client_id", "discovery_hash").
		Where("mcp_client_id = ? AND auth_mode IN ?", mcpClientID, []string{string(schemas.MCPAuthModeUser), string(schemas.MCPAuthModeVK)}).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list mcp per-user discovery bindings: %w", err)
	}
	return rows, nil
}

// GetMCPPerUserDiscoveryToolCallerCounts returns, for each of the clients,
// every tool name in its user and virtual-key callers' discoveries with how many
// of those discoveries include it. Callers who see the same tools share a
// discovery hash, so one query reads one row per distinct discovery with its
// number of holders, and decodes only the tool names of that row.
func (s *RDBConfigStore) GetMCPPerUserDiscoveryToolCallerCounts(ctx context.Context, mcpClientIDs []string) (map[string]map[string]int, error) {
	counts := make(map[string]map[string]int)
	if len(mcpClientIDs) == 0 {
		return counts, nil
	}
	distinct := s.DB().WithContext(ctx).Model(&tables.TableMCPPerUserDiscovery{}).
		Select("MIN(id) AS id, COUNT(*) AS callers").
		Where("mcp_client_id IN ? AND auth_mode IN ?", mcpClientIDs, []string{string(schemas.MCPAuthModeUser), string(schemas.MCPAuthModeVK)}).
		Group("mcp_client_id, discovery_hash")
	var rows []struct {
		MCPClientID string
		ToolsJSON   string
		Callers     int
	}
	if err := s.DB().WithContext(ctx).Table("mcp_per_user_discoveries AS d").
		Select("d.mcp_client_id, d.tools_json, g.callers").
		Joins("JOIN (?) AS g ON g.id = d.id", distinct).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to count the tools of mcp per-user discoveries: %w", err)
	}
	for _, row := range rows {
		var tools map[string]json.RawMessage
		if err := sonic.UnmarshalString(row.ToolsJSON, &tools); err != nil {
			return nil, fmt.Errorf("failed to read the tool names of a per-user discovery of mcp client %s: %w", row.MCPClientID, err)
		}
		clientCounts := counts[row.MCPClientID]
		if clientCounts == nil {
			clientCounts = make(map[string]int, len(tools))
			counts[row.MCPClientID] = clientCounts
		}
		for name := range tools {
			clientCounts[name] += row.Callers
		}
	}
	return counts, nil
}

// MCPPerUserDiscoveryNames is what the callers' discoveries of one client hold,
// by name only, each list sorted: tool and prompt names without the client
// prefix, resource URIs and resource template URIs.
type MCPPerUserDiscoveryNames struct {
	Tools             []string
	Prompts           []string
	Resources         []string
	ResourceTemplates []string
}

// GetMCPPerUserDiscoveryNames returns, for each of the clients, the union of
// the names its user and virtual-key callers' discoveries hold. Callers who see
// the same discovery share its hash, so one row per distinct discovery is read,
// and only the names in it are decoded.
func (s *RDBConfigStore) GetMCPPerUserDiscoveryNames(ctx context.Context, mcpClientIDs []string) (map[string]MCPPerUserDiscoveryNames, error) {
	names := make(map[string]MCPPerUserDiscoveryNames)
	if len(mcpClientIDs) == 0 {
		return names, nil
	}
	distinct := s.DB().WithContext(ctx).Model(&tables.TableMCPPerUserDiscovery{}).
		Select("MIN(id) AS id").
		Where("mcp_client_id IN ? AND auth_mode IN ?", mcpClientIDs, []string{string(schemas.MCPAuthModeUser), string(schemas.MCPAuthModeVK)}).
		Group("mcp_client_id, discovery_hash")
	var rows []struct {
		MCPClientID           string
		ToolsJSON             string
		PromptsJSON           string
		ResourcesJSON         string
		ResourceTemplatesJSON string
	}
	if err := s.DB().WithContext(ctx).Table("mcp_per_user_discoveries AS d").
		Select("d.mcp_client_id, d.tools_json, d.prompts_json, d.resources_json, d.resource_templates_json").
		Joins("JOIN (?) AS g ON g.id = d.id", distinct).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read the names in mcp per-user discoveries: %w", err)
	}
	sets := make(map[string]*[4]map[string]struct{})
	add := func(set map[string]struct{}, name string) {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	for _, row := range rows {
		set := sets[row.MCPClientID]
		if set == nil {
			set = &[4]map[string]struct{}{{}, {}, {}, {}}
			sets[row.MCPClientID] = set
		}
		var tools map[string]json.RawMessage
		if err := sonic.UnmarshalString(row.ToolsJSON, &tools); err != nil {
			return nil, fmt.Errorf("failed to read the tool names of a per-user discovery of mcp client %s: %w", row.MCPClientID, err)
		}
		for name := range tools {
			add(set[0], name)
		}
		var prompts []struct {
			Name string `json:"name"`
		}
		var resources []struct {
			URI string `json:"uri"`
		}
		var templates []struct {
			URITemplate string `json:"uriTemplate"`
		}
		for _, list := range []struct {
			raw  string
			into any
		}{{row.PromptsJSON, &prompts}, {row.ResourcesJSON, &resources}, {row.ResourceTemplatesJSON, &templates}} {
			if list.raw == "" {
				continue
			}
			if err := sonic.UnmarshalString(list.raw, list.into); err != nil {
				return nil, fmt.Errorf("failed to read the prompts and resources of a per-user discovery of mcp client %s: %w", row.MCPClientID, err)
			}
		}
		for _, prompt := range prompts {
			add(set[1], prompt.Name)
		}
		for _, resource := range resources {
			add(set[2], resource.URI)
		}
		for _, template := range templates {
			add(set[3], template.URITemplate)
		}
	}
	sorted := func(set map[string]struct{}) []string {
		if len(set) == 0 {
			return nil
		}
		list := make([]string, 0, len(set))
		for name := range set {
			list = append(list, name)
		}
		sort.Strings(list)
		return list
	}
	for clientID, set := range sets {
		names[clientID] = MCPPerUserDiscoveryNames{
			Tools:             sorted(set[0]),
			Prompts:           sorted(set[1]),
			Resources:         sorted(set[2]),
			ResourceTemplates: sorted(set[3]),
		}
	}
	return names, nil
}

// GetMCPPerUserDiscoverySummaries returns the discovery each user and
// virtual-key binding holds, with only the identity columns, the counts and
// discovered_at read. One query matches the clients and identities asked for;
// since those lists can pair a user with a client they were not asked about,
// only the exact bindings asked are kept.
func (s *RDBConfigStore) GetMCPPerUserDiscoverySummaries(ctx context.Context, bindings []MCPPerUserDiscoveryBinding) (map[MCPPerUserDiscoveryBinding]tables.TableMCPPerUserDiscovery, error) {
	summaries := make(map[MCPPerUserDiscoveryBinding]tables.TableMCPPerUserDiscovery)
	asked := make(map[MCPPerUserDiscoveryBinding]struct{}, len(bindings))
	clientIDs := make(map[string]struct{})
	userIDs := make(map[string]struct{})
	vkIDs := make(map[string]struct{})
	for _, binding := range bindings {
		if strings.TrimSpace(binding.Identity) == "" || strings.TrimSpace(binding.MCPClientID) == "" {
			continue
		}
		switch binding.Mode {
		case schemas.MCPAuthModeUser:
			userIDs[binding.Identity] = struct{}{}
		case schemas.MCPAuthModeVK:
			vkIDs[binding.Identity] = struct{}{}
		default:
			continue
		}
		clientIDs[binding.MCPClientID] = struct{}{}
		asked[binding] = struct{}{}
	}
	if len(asked) == 0 {
		return summaries, nil
	}
	var rows []tables.TableMCPPerUserDiscovery
	if err := s.DB().WithContext(ctx).
		Select("auth_mode", "user_id", "virtual_key_id", "mcp_client_id", "tool_count", "prompt_count", "resource_count", "discovered_at").
		Where("mcp_client_id IN ?", slices.Collect(maps.Keys(clientIDs))).
		Where("((auth_mode = ? AND user_id IN ?) OR (auth_mode = ? AND virtual_key_id IN ?))",
			string(schemas.MCPAuthModeUser), slices.Collect(maps.Keys(userIDs)),
			string(schemas.MCPAuthModeVK), slices.Collect(maps.Keys(vkIDs))).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read mcp per-user discovery summaries: %w", err)
	}
	for _, row := range rows {
		binding := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthMode(row.AuthMode), Identity: row.Identity(), MCPClientID: row.MCPClientID}
		if _, ok := asked[binding]; ok {
			summaries[binding] = row
		}
	}
	return summaries, nil
}

// GetMCPPerUserDiscoveryByMode looks up the discovery for one (mode, identity,
// mcp client) binding. Returns nil, nil when the binding has none.
func (s *RDBConfigStore) GetMCPPerUserDiscoveryByMode(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPPerUserDiscovery, error) {
	if strings.TrimSpace(identity) == "" || strings.TrimSpace(mcpClientID) == "" {
		return nil, nil
	}
	q, err := perUserDiscoveryScope(s.DB().WithContext(ctx), mode, identity, mcpClientID)
	if err != nil {
		return nil, err
	}
	var row tables.TableMCPPerUserDiscovery
	if err := q.First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get mcp per-user discovery (mode=%s): %w", mode, err)
	}
	return &row, nil
}

// UpsertMCPPerUserDiscovery atomically inserts or updates the discovery for its
// (auth_mode, identity, mcp_client_id) binding. The row represents the
// binding, so a re-discovery keeps the existing row's ID and CreatedAt and
// replaces the discovery columns wholesale: every write carries a complete
// discovery result, and merging would keep tools the upstream has since
// withdrawn. Mirrors UpsertMCPPerUserHeaderCredential.
func (s *RDBConfigStore) UpsertMCPPerUserDiscovery(ctx context.Context, discovery *tables.TableMCPPerUserDiscovery) error {
	if discovery == nil {
		return fmt.Errorf("per-user discovery is nil")
	}
	identity := discovery.Identity()
	if strings.TrimSpace(identity) == "" || strings.TrimSpace(discovery.MCPClientID) == "" {
		return fmt.Errorf("per-user discovery needs both an identity and an mcp client id")
	}
	mode := schemas.MCPAuthMode(discovery.AuthMode)
	if discovery.DiscoveredAt.IsZero() {
		discovery.DiscoveredAt = time.Now()
	}
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q, err := perUserDiscoveryScope(dbForUpdate(tx), mode, identity, discovery.MCPClientID)
		if err != nil {
			return err
		}
		var existing tables.TableMCPPerUserDiscovery
		lookupErr := q.First(&existing).Error
		if lookupErr == nil {
			discovery.ID = existing.ID
			discovery.CreatedAt = existing.CreatedAt
			return tx.Save(discovery).Error
		}
		if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to query mcp per-user discovery: %w", lookupErr)
		}
		if discovery.ID == "" {
			discovery.ID = uuid.New().String()
		}
		if err := tx.Create(discovery).Error; err != nil {
			return fmt.Errorf("failed to create mcp per-user discovery: %w", err)
		}
		return nil
	})
}

// DeleteMCPPerUserDiscovery removes the discovery for one binding. Removing
// one that does not exist is not an error.
func (s *RDBConfigStore) DeleteMCPPerUserDiscovery(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) error {
	if strings.TrimSpace(identity) == "" || strings.TrimSpace(mcpClientID) == "" {
		return nil
	}
	q, err := perUserDiscoveryScope(s.DB().WithContext(ctx), mode, identity, mcpClientID)
	if err != nil {
		return err
	}
	if err := q.Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete mcp per-user discovery (mode=%s): %w", mode, err)
	}
	return nil
}

// DeleteMCPPerUserDiscoveriesByClient removes every caller's discovery for one
// client: the client was deleted, changed auth type, or had per-user discovery
// turned off.
func (s *RDBConfigStore) DeleteMCPPerUserDiscoveriesByClient(ctx context.Context, mcpClientID string) error {
	if strings.TrimSpace(mcpClientID) == "" {
		return nil
	}
	if err := s.DB().WithContext(ctx).Where("mcp_client_id = ?", mcpClientID).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete mcp per-user discoveries for client %s: %w", mcpClientID, err)
	}
	return nil
}

// A caller's discovery lives only as long as the credential it was made with is
// usable. The helpers below delete discoveries inside the transaction that
// deletes or invalidates their credentials, so the two never disagree.

// deleteCredentialDiscovery deletes the discovery made with one credential, given
// its binding columns. Only user and virtual-key callers keep one, so a shared,
// admin or session credential deletes nothing.
func deleteCredentialDiscovery(tx *gorm.DB, mode string, userID, virtualKeyID *string, mcpClientID string) error {
	var identity string
	switch schemas.MCPAuthMode(mode) {
	case schemas.MCPAuthModeUser:
		if userID != nil {
			identity = *userID
		}
	case schemas.MCPAuthModeVK:
		if virtualKeyID != nil {
			identity = *virtualKeyID
		}
	}
	if strings.TrimSpace(identity) == "" || strings.TrimSpace(mcpClientID) == "" {
		return nil
	}
	q, err := perUserDiscoveryScope(tx, schemas.MCPAuthMode(mode), identity, mcpClientID)
	if err != nil {
		return err
	}
	if err := q.Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete the per-user discovery made with a credential (mode=%s): %w", mode, err)
	}
	return nil
}

// deleteClientDiscoveries deletes every caller's discovery of one client.
func deleteClientDiscoveries(tx *gorm.DB, mcpClientID string) error {
	if strings.TrimSpace(mcpClientID) == "" {
		return nil
	}
	if err := tx.Where("mcp_client_id = ?", mcpClientID).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete the per-user discoveries of mcp client %s: %w", mcpClientID, err)
	}
	return nil
}

// deleteDiscoveriesOfCredentials deletes the discoveries made with the
// credentials credentials selects, a query on table about to delete them.
func deleteDiscoveriesOfCredentials(tx *gorm.DB, credentials *gorm.DB, table string) error {
	sameBinding := credentials.Select("1").Where(
		table+".mcp_client_id = mcp_per_user_discoveries.mcp_client_id AND "+table+".auth_mode = mcp_per_user_discoveries.auth_mode AND "+
			"(("+table+".auth_mode = ? AND "+table+".user_id = mcp_per_user_discoveries.user_id) OR ("+table+".auth_mode = ? AND "+table+".virtual_key_id = mcp_per_user_discoveries.virtual_key_id))",
		string(schemas.MCPAuthModeUser), string(schemas.MCPAuthModeVK))
	if err := tx.Where("EXISTS (?)", sameBinding).Delete(&tables.TableMCPPerUserDiscovery{}).Error; err != nil {
		return fmt.Errorf("failed to delete the per-user discoveries of swept %s: %w", table, err)
	}
	return nil
}
