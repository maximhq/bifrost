package configstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Configstore gives accepted callbacks crash durability, prompt reads, and
// transactional retry updates. Memory KV is ephemeral, and telemetry stores such
// as ClickHouse logstore are unsuitable for mutable queue state.

// Delivery diagnostics recorded in AgentPushConfig.SecretsSuspended: a legacy
// reference-shaped value, and ciphertext the current key cannot open. Neither
// carries a secret, and the legacy one never names the encryption key, so an
// operator can tell a stale reference from a key problem.
const (
	pushSecretsLegacyReference = "a callback secret was stored by an earlier release as a gateway env or vault reference and is never resolved; register the push configuration again"
	pushSecretsUndecryptable   = "a callback secret cannot be decrypted: encryption key unavailable or wrong; configure the key the secrets were stored with, or register the push configuration again"
)

// pushSecretValue returns the caller's bytes of one domain secret, or "" when
// it is absent. Only Val is read: a domain push secret is always the caller's
// literal value.
func pushSecretValue(v *schemas.SecretVar) string {
	if v == nil {
		return ""
	}
	return v.Val
}

// storedPushSecret returns the column value for one sealed secret; an empty
// secret is stored as NULL.
func storedPushSecret(value string) *tables.PushCallbackSecret {
	if value == "" {
		return nil
	}
	return new(tables.PushCallbackSecret(value))
}

// sealedPushSecrets is a registration's callback secrets in the form they are
// persisted, with the storage mode and encryption status written beside them.
type sealedPushSecrets struct {
	token, credentials string
	storage, status    string
}

// sealPushSecrets seals a registration's callback secrets: encrypted under one
// key snapshot (encrypt.EncryptStrict) with a key; the caller's exact bytes
// without one, except with vault writes, where secret-bearing registrations get
// schemas.ErrAgentPushSecretsNeedEncryptionKey. Reference-typed secrets are
// refused (Val may be resolved). Literal rows carry the literal marker as
// encryption status, which an older writer resets. O(secret length).
func sealPushSecrets(c *schemas.AgentPushConfig) (sealedPushSecrets, error) {
	if c.Token.IsFromSecret() || c.AuthCredentials.IsFromSecret() {
		return sealedPushSecrets{}, errors.New("push callback token and credentials must be the caller's literal values, not env or vault references")
	}
	token, credentials := pushSecretValue(c.Token), pushSecretValue(c.AuthCredentials)
	sealed, err := encrypt.EncryptStrict(token, credentials)
	switch {
	case err == nil:
		return sealedPushSecrets{token: sealed[0], credentials: sealed[1], storage: tables.PushSecretStorageEncrypted, status: tables.EncryptionStatusEncrypted}, nil
	case !errors.Is(err, encrypt.ErrEncryptionKeyNotInitialized):
		return sealedPushSecrets{}, fmt.Errorf("encrypt push callback secrets: %w", err)
	case (token != "" || credentials != "") && schemas.VaultStoreWriteEnabled():
		return sealedPushSecrets{}, schemas.ErrAgentPushSecretsNeedEncryptionKey
	default:
		return sealedPushSecrets{token: token, credentials: credentials, storage: tables.PushSecretStorageLiteral, status: tables.PushSecretStorageLiteral}, nil
	}
}

// pushConfigToTable flattens the domain push config into its row with its
// already sealed secrets, so the mode, both secret columns and the encryption
// status are persisted by one upsert.
func pushConfigToTable(c *schemas.AgentPushConfig, sealed sealedPushSecrets) tables.TableAgentPushConfig {
	return tables.TableAgentPushConfig{
		AgentName:        c.AgentName,
		TaskID:           c.TaskID,
		ConfigID:         c.ConfigID,
		URL:              c.URL,
		Tenant:           c.Tenant,
		Token:            storedPushSecret(sealed.token),
		AuthScheme:       c.AuthScheme,
		AuthCredentials:  storedPushSecret(sealed.credentials),
		IngressTokenHash: c.IngressTokenHash,
		EncryptionStatus: sealed.status,
		SecretStorage:    sealed.storage,
		CreatedAt:        c.CreatedAt,
		UpdatedAt:        c.UpdatedAt,
	}
}

// hasPushReferencePrefix reports whether a stored value is spelled like a
// gateway env or vault reference, the only spellings SecretVar resolves.
// Ciphertext is base64 and never starts with either prefix.
func hasPushReferencePrefix(value *tables.PushCallbackSecret) bool {
	return value != nil && (strings.HasPrefix(string(*value), "env.") || strings.HasPrefix(string(*value), "vault."))
}

// readPushSecrets returns a row's callback secrets as the caller's literal
// values, or a suspension reason. No env or vault resolver is ever called.
// A row this store wrote in literal mode (both markers) is returned byte for
// byte. Any other row (an earlier release's, or one an older node rewrote) is
// classified from its values: a reference-shaped value suspends the row,
// encrypted values are decrypted, and any decryption failure suspends the row
// so one column is never sent without its sibling. Other plain-text values lose
// surrounding double quotes, as the earlier reader did. O(secret length).
func readPushSecrets(row *tables.TableAgentPushConfig) (token, credentials *schemas.SecretVar, suspended string) {
	encrypted := row.EncryptionStatus == tables.EncryptionStatusEncrypted
	literal := row.SecretStorage == tables.PushSecretStorageLiteral && row.EncryptionStatus == tables.PushSecretStorageLiteral
	if !literal && (hasPushReferencePrefix(row.Token) || hasPushReferencePrefix(row.AuthCredentials)) {
		return nil, nil, pushSecretsLegacyReference
	}
	open := func(stored *tables.PushCallbackSecret) (*schemas.SecretVar, bool) {
		if stored == nil {
			return nil, true
		}
		value := string(*stored)
		if encrypted && value != "" {
			plain, err := encrypt.Decrypt(value)
			if err != nil {
				return nil, false
			}
			value = plain
		} else if !encrypted && !literal {
			value = strings.Trim(value, `"`)
		}
		return &schemas.SecretVar{Val: value, SecretType: schemas.SecretTypePlainText}, true
	}
	token, tokenOK := open(row.Token)
	credentials, credentialsOK := open(row.AuthCredentials)
	if !tokenOK || !credentialsOK {
		return nil, nil, pushSecretsUndecryptable
	}
	return token, credentials, ""
}

// tableToPushConfig converts a row to the domain push config with its secrets
// read by readPushSecrets. A suspended row converts without error, carrying the
// reason and no secrets, so lookups that need only metadata still succeed.
func tableToPushConfig(row tables.TableAgentPushConfig) *schemas.AgentPushConfig {
	token, credentials, suspended := readPushSecrets(&row)
	return &schemas.AgentPushConfig{
		AgentName:        row.AgentName,
		TaskID:           row.TaskID,
		ConfigID:         row.ConfigID,
		URL:              row.URL,
		Tenant:           row.Tenant,
		Token:            token,
		AuthScheme:       row.AuthScheme,
		AuthCredentials:  credentials,
		IngressTokenHash: row.IngressTokenHash,
		SecretsSuspended: suspended,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

// pushMetadataColumns are the push configuration columns every read except
// delivery needs; the secret columns are never loaded for them.
var pushMetadataColumns = []string{"agent_name", "task_id", "config_id", "url", "tenant", "auth_scheme", "ingress_token_hash", "created_at", "updated_at"}

// tableToPushMetadata converts a metadata-only row (pushMetadataColumns) to the
// domain push config, which then carries no secrets.
func tableToPushMetadata(row tables.TableAgentPushConfig) schemas.AgentPushConfig {
	return schemas.AgentPushConfig{
		AgentName:        row.AgentName,
		TaskID:           row.TaskID,
		ConfigID:         row.ConfigID,
		URL:              row.URL,
		Tenant:           row.Tenant,
		AuthScheme:       row.AuthScheme,
		IngressTokenHash: row.IngressTokenHash,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

// tablesToPushMetadata converts listed metadata-only rows (tableToPushMetadata).
func tablesToPushMetadata(rows []tables.TableAgentPushConfig) []schemas.AgentPushConfig {
	result := make([]schemas.AgentPushConfig, 0, len(rows))
	for _, row := range rows {
		result = append(result, tableToPushMetadata(row))
	}
	return result
}

// PrepareAgentPushConfig seals a registration's callback secrets now
// (sealPushSecrets) and returns the save that persists them, so a caller can
// learn that the secrets cannot be stored before it changes any upstream state.
// The save reads the config's metadata when it runs, so the caller may still
// set the config ID the upstream assigned.
func (s *RDBConfigStore) PrepareAgentPushConfig(config *schemas.AgentPushConfig) (func(ctx context.Context) error, error) {
	sealed, err := sealPushSecrets(config)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		row := pushConfigToTable(config, sealed)
		return s.DB().WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "agent_name"}, {Name: "task_id"}, {Name: "config_id"}},
			UpdateAll: true,
		}).Create(&row).Error
	}, nil
}

// SaveAgentPushConfig upserts one push callback registration. Upsert semantics
// match the A2A contract for setting a push configuration: re-registering the
// same (agent, task, config) key replaces the callback wholesale.
func (s *RDBConfigStore) SaveAgentPushConfig(ctx context.Context, config *schemas.AgentPushConfig) error {
	save, err := s.PrepareAgentPushConfig(config)
	if err != nil {
		return err
	}
	return save(ctx)
}

// BindAgentPushConfigTask attaches a task id to the exact pending embedded
// push config identified by its ingress token hash and internal pending task id.
// A row already bound by another path is left untouched.
func (s *RDBConfigStore) BindAgentPushConfigTask(ctx context.Context, agentName, ingressTokenHash, pendingTaskID, taskID string) error {
	return s.DB().WithContext(ctx).Model(&tables.TableAgentPushConfig{}).
		Where("agent_name = ? AND ingress_token_hash = ? AND task_id = ?", agentName, ingressTokenHash, pendingTaskID).
		Updates(map[string]any{"task_id": taskID, "updated_at": time.Now().UTC()}).Error
}

// GetAgentPushConfig loads one push config with its callback secrets, for
// delivery; a missing row is reported as (nil, nil) so callers outside this
// module need no error sentinel.
func (s *RDBConfigStore) GetAgentPushConfig(ctx context.Context, agentName, taskID, configID string) (*schemas.AgentPushConfig, error) {
	var row tables.TableAgentPushConfig
	err := s.DB().WithContext(ctx).First(&row, "agent_name = ? AND task_id = ? AND config_id = ?", agentName, taskID, configID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return tableToPushConfig(row), nil
}

// GetAgentPushConfigMetadata loads one push config's metadata without its
// callback secrets, for protocol reads that never return them; a missing row
// is reported as (nil, nil).
func (s *RDBConfigStore) GetAgentPushConfigMetadata(ctx context.Context, agentName, taskID, configID string) (*schemas.AgentPushConfig, error) {
	var row tables.TableAgentPushConfig
	err := s.DB().WithContext(ctx).Select(pushMetadataColumns).First(&row, "agent_name = ? AND task_id = ? AND config_id = ?", agentName, taskID, configID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	config := tableToPushMetadata(row)
	return &config, nil
}

// GetAgentPushConfigByIngressTokenHash resolves the push config an upstream push
// authenticated with, by the SHA-256 digest of the presented ingress token. It
// loads metadata only: the ingress never needs the callback secrets. A missing
// row is reported as (nil, nil).
func (s *RDBConfigStore) GetAgentPushConfigByIngressTokenHash(ctx context.Context, agentName, hash string) (*schemas.AgentPushConfig, error) {
	var row tables.TableAgentPushConfig
	err := s.DB().WithContext(ctx).Select(pushMetadataColumns).First(&row, "agent_name = ? AND ingress_token_hash = ?", agentName, hash).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	config := tableToPushMetadata(row)
	return &config, nil
}

// ListAgentPushConfigs returns the metadata of every push config stored for
// one task in stable order, without callback secrets.
func (s *RDBConfigStore) ListAgentPushConfigs(ctx context.Context, agentName, taskID string) ([]schemas.AgentPushConfig, error) {
	var rows []tables.TableAgentPushConfig
	if err := s.DB().WithContext(ctx).Select(pushMetadataColumns).Order("config_id ASC").Find(&rows, "agent_name = ? AND task_id = ?", agentName, taskID).Error; err != nil {
		return nil, err
	}
	return tablesToPushMetadata(rows), nil
}

// ListAgentPushConfigsPaginated returns one filtered management page of push
// config metadata, without callback secrets, in stable order and the total
// number of matching rows before pagination.
func (s *RDBConfigStore) ListAgentPushConfigsPaginated(ctx context.Context, params schemas.AgentPushConfigQuery) ([]schemas.AgentPushConfig, int64, error) {
	query := s.DB().WithContext(ctx).Model(&tables.TableAgentPushConfig{})
	if len(params.AgentNames) > 0 {
		query = query.Where("agent_name IN ?", params.AgentNames)
	}
	for column, value := range map[string]string{"task_id": params.TaskID, "config_id": params.ConfigID, "url": params.URL} {
		if value != "" {
			query = query.Where("LOWER("+column+") LIKE ?", "%"+strings.ToLower(value)+"%")
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []tables.TableAgentPushConfig
	if err := query.Select(pushMetadataColumns).Order("updated_at DESC, agent_name ASC, task_id ASC, config_id ASC").Offset(params.Offset).Limit(params.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return tablesToPushMetadata(rows), total, nil
}

// ListAgentPushConfigAgentNames returns every distinct Agent name represented by
// stored push configurations, independent of the current page and filters.
func (s *RDBConfigStore) ListAgentPushConfigAgentNames(ctx context.Context) ([]string, error) {
	var names []string
	if err := s.DB().WithContext(ctx).Model(&tables.TableAgentPushConfig{}).Distinct("agent_name").Order("agent_name ASC").Pluck("agent_name", &names).Error; err != nil {
		return nil, err
	}
	return names, nil
}

// DeleteAgentPushConfig removes one push config, reporting whether a row
// existed. Deletion is idempotent so a repeated protocol delete is not an error.
func (s *RDBConfigStore) DeleteAgentPushConfig(ctx context.Context, agentName, taskID, configID string) (bool, error) {
	result := s.DB().WithContext(ctx).Delete(&tables.TableAgentPushConfig{}, "agent_name = ? AND task_id = ? AND config_id = ?", agentName, taskID, configID)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// DeletePendingAgentPushConfig removes only the exact pending row created by
// one embedded send. If ingress already bound it to a durable task ID, the row
// no longer matches and remains intact.
func (s *RDBConfigStore) DeletePendingAgentPushConfig(ctx context.Context, agentName, ingressTokenHash, pendingTaskID string) (bool, error) {
	result := s.DB().WithContext(ctx).Delete(&tables.TableAgentPushConfig{}, "agent_name = ? AND ingress_token_hash = ? AND task_id = ?", agentName, ingressTokenHash, pendingTaskID)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// CreateAgentPushDeliveryIfNotExists inserts one outbox row unless a row with the
// same content-digest ID already exists, reporting whether a new row was
// created. This is the deduplication point for upstream retransmissions.
func (s *RDBConfigStore) CreateAgentPushDeliveryIfNotExists(ctx context.Context, delivery *schemas.AgentPushDelivery) (bool, error) {
	row := tables.TableAgentPushDelivery{
		ID:            delivery.ID,
		AgentName:     delivery.AgentName,
		TaskID:        delivery.TaskID,
		ConfigID:      delivery.ConfigID,
		Payload:       delivery.Payload,
		Status:        delivery.Status,
		Attempts:      delivery.Attempts,
		NextAttemptAt: delivery.NextAttemptAt,
		LastError:     delivery.LastError,
		CreatedAt:     delivery.CreatedAt,
		UpdatedAt:     delivery.UpdatedAt,
	}
	result := s.DB().WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// ListDueAgentPushDeliveries returns pending outbox rows whose next attempt time
// has arrived, oldest first, bounded so one relay pass cannot load the whole
// backlog.
func (s *RDBConfigStore) ListDueAgentPushDeliveries(ctx context.Context, now time.Time, limit int) ([]schemas.AgentPushDelivery, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("delivery batch limit must be positive")
	}
	var rows []tables.TableAgentPushDelivery
	if err := s.DB().WithContext(ctx).
		Where("status = ? AND next_attempt_at <= ? AND (claimed_until IS NULL OR claimed_until < ?)", schemas.AgentPushDeliveryStatusPending, now, now).
		Order("next_attempt_at ASC, id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]schemas.AgentPushDelivery, 0, len(rows))
	for _, row := range rows {
		result = append(result, schemas.AgentPushDelivery{
			ID:            row.ID,
			AgentName:     row.AgentName,
			TaskID:        row.TaskID,
			ConfigID:      row.ConfigID,
			Payload:       row.Payload,
			Status:        row.Status,
			Attempts:      row.Attempts,
			NextAttemptAt: row.NextAttemptAt,
			LastError:     row.LastError,
			CreatedAt:     row.CreatedAt,
			UpdatedAt:     row.UpdatedAt,
		})
	}
	return result, nil
}

// ClaimAgentPushDelivery atomically leases one due pending delivery and returns
// its current persisted state. The exact lease expiry also fences the outcome
// update, so an attempt that outlives its lease cannot overwrite a later
// owner's result.
func (s *RDBConfigStore) ClaimAgentPushDelivery(ctx context.Context, id, runnerID string, leaseUntil time.Time) (*schemas.AgentPushDelivery, error) {
	now := time.Now().UTC()
	leaseUntil = normalizeLeaseTime(leaseUntil)
	if !leaseUntil.After(now) {
		return nil, fmt.Errorf("agent push delivery lease must expire in the future")
	}
	result := s.DB().WithContext(ctx).Model(&tables.TableAgentPushDelivery{}).
		Where("id = ? AND status = ? AND next_attempt_at <= ? AND (claimed_until IS NULL OR claimed_until < ?)", id, schemas.AgentPushDeliveryStatusPending, now, now).
		Updates(map[string]any{"claimed_by": runnerID, "claimed_until": leaseUntil})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	var row tables.TableAgentPushDelivery
	if err := s.DB().WithContext(ctx).
		Where("id = ? AND claimed_by = ? AND claimed_until = ?", id, runnerID, leaseUntil).
		First(&row).Error; err != nil {
		return nil, err
	}
	return &schemas.AgentPushDelivery{
		ID:            row.ID,
		AgentName:     row.AgentName,
		TaskID:        row.TaskID,
		ConfigID:      row.ConfigID,
		Payload:       row.Payload,
		Status:        row.Status,
		Attempts:      row.Attempts,
		NextAttemptAt: row.NextAttemptAt,
		LastError:     row.LastError,
		CreatedAt:     row.CreatedAt,
		UpdatedAt:     row.UpdatedAt,
	}, nil
}

// PruneAgentPushDeliveries removes only terminal rows whose final outcome is
// strictly older than before. Pending work and recent deduplication IDs remain.
func (s *RDBConfigStore) PruneAgentPushDeliveries(ctx context.Context, before time.Time) error {
	return s.DB().WithContext(ctx).
		Where("status IN ? AND updated_at < ?", []string{schemas.AgentPushDeliveryStatusDelivered, schemas.AgentPushDeliveryStatusDead}, before).
		Delete(&tables.TableAgentPushDelivery{}).Error
}

// UpdateAgentPushDeliveryOutcome records one attempt's result and releases its
// claim. The ownership fence prevents a stale worker from changing a row that
// another relay reclaimed after lease expiry.
func (s *RDBConfigStore) UpdateAgentPushDeliveryOutcome(ctx context.Context, delivery *schemas.AgentPushDelivery, runnerID string, leaseUntil time.Time) error {
	result := s.DB().WithContext(ctx).Model(&tables.TableAgentPushDelivery{}).
		Where("id = ? AND claimed_by = ? AND claimed_until = ?", delivery.ID, runnerID, normalizeLeaseTime(leaseUntil)).
		Updates(map[string]any{
			"status":          delivery.Status,
			"attempts":        delivery.Attempts,
			"next_attempt_at": delivery.NextAttemptAt,
			"last_error":      delivery.LastError,
			"claimed_by":      "",
			"claimed_until":   nil,
			"updated_at":      delivery.UpdatedAt,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("agent push delivery not found or no longer owned by caller")
	}
	return nil
}
