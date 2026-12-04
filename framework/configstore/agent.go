package configstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// registrationToTable flattens the domain credential structs into the columns the
// registration row actually stores. The mode column is derived from credential
// presence rather than supplied by callers, so "none" and "gateway_managed" can
// never disagree with whether a secret was persisted.
func cloneUpstreamAuth(auth *schemas.UpstreamAuth) *schemas.UpstreamAuth {
	if auth == nil {
		return nil
	}
	clone := *auth
	clone.Headers = make(map[string]schemas.SecretVar, len(auth.Headers))
	for name, value := range auth.Headers {
		clone.Headers[name] = *value.Clone()
	}
	clone.SecuritySchemes = slices.Clone(auth.SecuritySchemes)
	if auth.OAuth != nil {
		oauth := *auth.OAuth
		oauth.ClientID = auth.OAuth.ClientID.Clone()
		oauth.ClientSecret = auth.OAuth.ClientSecret.Clone()
		oauth.Scopes = slices.Clone(auth.OAuth.Scopes)
		clone.OAuth = &oauth
	}
	clone.TokenExchange = auth.TokenExchange.Clone()
	clone.PerUserOAuth = auth.PerUserOAuth.Clone()
	if auth.TLS != nil {
		tlsConfig := *auth.TLS
		tlsConfig.CACertPEM = auth.TLS.CACertPEM.Clone()
		tlsConfig.ClientCertPEM = auth.TLS.ClientCertPEM.Clone()
		tlsConfig.ClientKeyPEM = auth.TLS.ClientKeyPEM.Clone()
		clone.TLS = &tlsConfig
	}
	return &clone
}

func registrationToTable(r *schemas.AgentRegistration) tables.TableAgentRegistration {
	return tables.TableAgentRegistration{Name: r.Name, AgentCardURL: r.AgentCardURL, Enabled: r.Enabled, AllowByDefault: r.AllowByDefault, ForwardAcceptedCredential: r.ForwardAcceptedCredential, ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth, DiscoveryAuth: cloneUpstreamAuth(r.DiscoveryAuth), CredentialOrigins: slices.Clone(r.CredentialOrigins), AllowedCallerHeaders: slices.Clone(r.AllowedCallerHeaders), DeniedCallerHeaders: slices.Clone(r.DeniedCallerHeaders), RequirePublicTarget: r.RequirePublicTarget, RuntimeAuth: cloneUpstreamAuth(r.RuntimeAuth), IdPClientID: idpClientIDColumn(r.IdPClientID), ConfigHash: r.ConfigHash, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// idpClientIDColumn stores an empty identity-provider client ID as NULL, so the
// unique index holds only linked clients.
func idpClientIDColumn(clientID string) *string {
	if clientID == "" {
		return nil
	}
	return &clientID
}

// tableToRegistration rebuilds the domain registration from its row and its grant
// rows. Grants are sorted here so the runtime can binary-search authorization
// without re-sorting, and a credential is reconstructed only when a usable secret
// exists. A NULL caller header allowlist, on rows written before the column
// existed, reads as the default ["*"], and a NULL client ID as none.
func tableToRegistration(r tables.TableAgentRegistration, grants []string) schemas.AgentRegistration {
	sort.Strings(grants)
	allowedCallerHeaders := schemas.WhiteList(slices.Clone(r.AllowedCallerHeaders))
	if allowedCallerHeaders == nil {
		allowedCallerHeaders = schemas.WhiteList{"*"}
	}
	registration := schemas.AgentRegistration{AllowedCallerHeaders: allowedCallerHeaders, DeniedCallerHeaders: slices.Clone(r.DeniedCallerHeaders), Name: r.Name, AgentCardURL: r.AgentCardURL, Enabled: r.Enabled, AllowByDefault: r.AllowByDefault, ForwardAcceptedCredential: r.ForwardAcceptedCredential, ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth, DiscoveryAuth: r.DiscoveryAuth, RuntimeAuth: r.RuntimeAuth, CredentialOrigins: slices.Clone(r.CredentialOrigins), RequirePublicTarget: r.RequirePublicTarget, VirtualKeyIDs: grants, ConfigHash: r.ConfigHash, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	if r.IdPClientID != nil {
		registration.IdPClientID = *r.IdPClientID
	}
	return registration
}

// missingFrom returns the requested items that are absent from found, preserving
// the order of requested.
func missingFrom(requested, found []string) []string {
	foundSet := make(map[string]struct{}, len(found))
	for _, item := range found {
		foundSet[item] = struct{}{}
	}
	missing := make([]string, 0, len(requested)-len(found))
	for _, item := range requested {
		if _, ok := foundSet[item]; !ok {
			missing = append(missing, item)
		}
	}
	return missing
}

// validateAgentVirtualKeyIDs rejects grants that reference nonexistent virtual keys
// before any row is written, so a registration cannot be created or updated with
// unreachable grants. It runs inside the caller's transaction and names every
// missing ID so the API can return an actionable error.
func validateAgentVirtualKeyIDs(ctx context.Context, tx *gorm.DB, virtualKeyIDs []string) error {
	if len(virtualKeyIDs) == 0 {
		return nil
	}
	ids := slices.Clone(virtualKeyIDs)
	sort.Strings(ids)
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			return errors.New("duplicate virtual key ID: " + id)
		}
	}
	var found []string
	if err := tx.WithContext(ctx).Model(&tables.TableVirtualKey{}).Where("id IN ?", ids).Order("id ASC").Pluck("id", &found).Error; err != nil {
		return err
	}
	if len(found) == len(ids) {
		return nil
	}
	return errors.New("virtual key IDs were not found: " + strings.Join(missingFrom(ids, found), ", "))
}

// CreateAgentRegistration persists a registration and its direct virtual-key grants
// in one transaction, so a caller never observes an agent without its intended
// grants or grants without their agent. Referenced virtual keys are validated first.
func (s *RDBConfigStore) CreateAgentRegistration(ctx context.Context, registration *schemas.AgentRegistration) error {
	var cleared []tables.TableOauthConfig
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := validateAgentVirtualKeyIDs(ctx, tx, registration.VirtualKeyIDs); err != nil {
			return err
		}
		// Check for an existing registration explicitly so callers get a clear,
		// backend-agnostic conflict error instead of a masked driver duplicate-key error.
		var count int64
		if err := tx.WithContext(ctx).Model(&tables.TableAgentRegistration{}).Where("name = ?", registration.Name).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return errors.New("agent with name '" + registration.Name + "' already exists")
		}
		if err := checkAgentIdPClientIDFree(tx, registration); err != nil {
			return err
		}
		// An agent of the same name deleted earlier may have left state a
		// sign-in wrote after the delete.
		var err error
		if cleared, err = deleteAgentOauthState(tx, registration.Name, false, ""); err != nil {
			return err
		}
		row := registrationToTable(registration)
		if err := tx.Create(&row).Error; err != nil {
			return agentIdPClientIDWriteError(err, registration)
		}
		for _, vkID := range registration.VirtualKeyIDs {
			if err := tx.Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: vkID, AgentName: registration.Name, CreatedAt: registration.CreatedAt}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.removeAgentClientSecrets(ctx, registration.Name, cleared)
	}
	return s.nameAgentIdPClientIDHolder(ctx, err)
}

// checkAgentIdPClientIDFree refuses a registration whose identity-provider
// client ID another agent already holds, naming that agent.
func checkAgentIdPClientIDFree(tx *gorm.DB, registration *schemas.AgentRegistration) error {
	if registration.IdPClientID == "" {
		return nil
	}
	var holders []string
	if err := tx.Model(&tables.TableAgentRegistration{}).Where("idp_client_id = ? AND name <> ?", registration.IdPClientID, registration.Name).Limit(1).Pluck("name", &holders).Error; err != nil {
		return err
	}
	if len(holders) > 0 {
		return &ErrAgentIdPClientIDInUse{ClientID: registration.IdPClientID, AgentName: holders[0]}
	}
	return nil
}

// agentIdPClientIDWriteError turns the unique index on idp_client_id refusing a
// registration write, when another writer linked the client after the check,
// into ErrAgentIdPClientIDInUse without the holder, which the transaction can
// no longer read; nameAgentIdPClientIDHolder fills it in.
func agentIdPClientIDWriteError(err error, registration *schemas.AgentRegistration) error {
	if registration.IdPClientID != "" && isUniqueConstraintError(err) && isAgentIdPClientIDViolation(err) {
		return &ErrAgentIdPClientIDInUse{ClientID: registration.IdPClientID}
	}
	return err
}

// isAgentIdPClientIDViolation reports whether err names the idp_client_id
// unique index (SQLite names the column, Postgres the index).
func isAgentIdPClientIDViolation(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "config_agent_registrations.idp_client_id") || strings.Contains(msg, "idx_config_agent_registrations_idp_client_id")
}

// nameAgentIdPClientIDHolder reads the agent holding the client ID of an
// ErrAgentIdPClientIDInUse raised by the unique index, after its transaction
// ended. The holder stays empty when that read fails or finds none.
func (s *RDBConfigStore) nameAgentIdPClientIDHolder(ctx context.Context, err error) error {
	var inUse *ErrAgentIdPClientIDInUse
	if !errors.As(err, &inUse) || inUse.AgentName != "" {
		return err
	}
	var holders []string
	if readErr := s.DB().WithContext(ctx).Model(&tables.TableAgentRegistration{}).Where("idp_client_id = ?", inUse.ClientID).Limit(1).Pluck("name", &holders).Error; readErr == nil && len(holders) > 0 {
		inUse.AgentName = holders[0]
	}
	return err
}

// UpdateAgentRegistration replaces a registration and its grants transactionally.
// The existing row is locked for update so concurrent writers cannot interleave,
// the immutable creation time is carried forward, and grants owned by this agent are
// deleted and rewritten so the request's list becomes the exact effective set.
// Changing a per_user_oauth input clears the agent's OAuth state in the same
// transaction, keeping its callers' credentials for them to sign in again;
// moving off per_user_oauth or to another card URL deletes them too (see
// deleteAgentOauthState).
func (s *RDBConfigStore) UpdateAgentRegistration(ctx context.Context, registration *schemas.AgentRegistration) error {
	var cleared []tables.TableOauthConfig
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "name = ?", registration.Name).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if usesPerUserOAuth(existing.RuntimeAuth) {
			// Callers' tokens were issued for the agent at the old card URL,
			// so they are not sent to another one.
			keeps := usesPerUserOAuth(registration.RuntimeAuth) && existing.AgentCardURL == registration.AgentCardURL
			if !keeps || existing.RuntimeAuth.PerUserOAuth.DiffersFrom(registration.RuntimeAuth.PerUserOAuth) {
				var err error
				if cleared, err = deleteAgentOauthState(tx, registration.Name, keeps, "the agent's OAuth settings changed"); err != nil {
					return err
				}
			}
		}
		if err := checkAgentIdPClientIDFree(tx, registration); err != nil {
			return err
		}
		row := registrationToTable(registration)
		row.CreatedAt = existing.CreatedAt
		row.EncryptionStatus = existing.EncryptionStatus
		if err := validateAgentVirtualKeyIDs(ctx, tx, registration.VirtualKeyIDs); err != nil {
			return err
		}
		// ConfigHash is written only when the caller supplies one (the config.json
		// sync). API updates carry an empty hash and must not clear the stored
		// checkpoint: leaving it stale is what lets split-mode reconciliation keep
		// UI/API edits when the file itself has not changed.
		fields := []string{"agent_card_url", "enabled", "allow_by_default", "forward_accepted_credential", "forward_accepted_credential_overrides_auth", "discovery_auth", "credential_origins", "allowed_caller_headers", "denied_caller_headers", "require_public_target", "runtime_auth", "idp_client_id", "encryption_status", "updated_at"}
		if registration.ConfigHash != "" {
			fields = append(fields, "config_hash")
		}
		if err := tx.Model(&row).Select(fields).Updates(&row).Error; err != nil {
			return agentIdPClientIDWriteError(err, registration)
		}
		if err := tx.Where("agent_name = ?", registration.Name).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
			return err
		}
		for _, vkID := range registration.VirtualKeyIDs {
			if err := tx.Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: vkID, AgentName: registration.Name, CreatedAt: registration.UpdatedAt}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.removeAgentClientSecrets(ctx, registration.Name, cleared)
	}
	return s.nameAgentIdPClientIDHolder(ctx, err)
}

// ListAgentRegistrations loads every registration plus all grants in two ordered
// queries and joins them in memory, avoiding a per-agent grant query during startup
// reload. Deterministic ordering keeps reload and API output stable. Registration
// rows are read on ScopedDB, so a request-driven read honors the caller's DAC scope;
// startup and cluster reloads carry no scope and see every agent.
func (s *RDBConfigStore) ListAgentRegistrations(ctx context.Context) ([]schemas.AgentRegistration, error) {
	var rows []tables.TableAgentRegistration
	if err := s.ScopedDB(ctx).Order("created_at ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	var grants []tables.TableVirtualKeyAgentGrant
	if err := s.DB().WithContext(ctx).Order("agent_name ASC, virtual_key_id ASC").Find(&grants).Error; err != nil {
		return nil, err
	}
	byAgent := make(map[string][]string)
	for _, grant := range grants {
		byAgent[grant.AgentName] = append(byAgent[grant.AgentName], grant.VirtualKeyID)
	}
	result := make([]schemas.AgentRegistration, 0, len(rows))
	for _, row := range rows {
		result = append(result, tableToRegistration(row, byAgent[row.Name]))
	}
	return result, nil
}

// GetAgentRegistration loads one registration with its grants, translating a missing
// row into ErrNotFound so handlers can map it to a 404 without inspecting GORM errors.
// The row is read on ScopedDB, so an agent outside the caller's DAC scope is also
// ErrNotFound, and the management routes that read it first answer 404 for it.
func (s *RDBConfigStore) GetAgentRegistration(ctx context.Context, name string) (*schemas.AgentRegistration, error) {
	var row tables.TableAgentRegistration
	if err := s.ScopedDB(ctx).First(&row, "config_agent_registrations.name = ?", name).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var grants []string
	if err := s.DB().WithContext(ctx).Model(&tables.TableVirtualKeyAgentGrant{}).Where("agent_name = ?", name).Order("virtual_key_id ASC").Pluck("virtual_key_id", &grants).Error; err != nil {
		return nil, err
	}
	result := tableToRegistration(row, grants)
	return &result, nil
}

// ReplaceVirtualKeyAgentGrants writes the same join table from the virtual-key side,
// so grants can be managed from either the agent APIs or the virtual-key APIs with
// identical results. It accepts an optional caller transaction so a virtual-key
// create/update can commit its grants atomically with the rest of that request, and
// otherwise opens its own. The virtual key row is locked for update, names are
// sorted and checked for empties, duplicates, and unknown agents before any write,
// and only the grants owned by this virtual key are replaced: an empty list clears
// them all, while omitting the field is the caller's decision not to call this at all.
func (s *RDBConfigStore) ReplaceVirtualKeyAgentGrants(ctx context.Context, virtualKeyID string, agentNames []string, tx ...*gorm.DB) error {
	txDB := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		txDB = tx[0]
	} else {
		return txDB.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.ReplaceVirtualKeyAgentGrants(ctx, virtualKeyID, agentNames, transaction)
		})
	}

	var virtualKey tables.TableVirtualKey
	if err := txDB.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).First(&virtualKey, "id = ?", virtualKeyID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	names := slices.Clone(agentNames)
	sort.Strings(names)
	for i, name := range names {
		if name == "" {
			return fmt.Errorf("%w: agent name cannot be empty", ErrInvalidAgentGrant)
		}
		if i > 0 && names[i-1] == name {
			return fmt.Errorf("%w: duplicate agent name: %s", ErrInvalidAgentGrant, name)
		}
	}
	if len(names) > 0 {
		var found []string
		if err := txDB.WithContext(ctx).Model(&tables.TableAgentRegistration{}).Where("name IN ?", names).Order("name ASC").Pluck("name", &found).Error; err != nil {
			return err
		}
		if len(found) != len(names) {
			return fmt.Errorf("%w: agent names were not found: %s", ErrInvalidAgentGrant, strings.Join(missingFrom(names, found), ", "))
		}
	}
	if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", virtualKeyID).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, name := range names {
		if err := txDB.WithContext(ctx).Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: virtualKeyID, AgentName: name, CreatedAt: now}).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteAgentRegistration removes the agent's grants and then the registration in one
// transaction, so no grant row can outlive the agent it references. A missing
// registration is reported as ErrNotFound rather than silently succeeding. The
// registration is locked first, as CreateAgentOauthClient locks it, so a client
// prepared meanwhile is stored before the OAuth state is cleared, or refused.
func (s *RDBConfigStore) DeleteAgentRegistration(ctx context.Context, name string) error {
	var cleared []tables.TableOauthConfig
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var registration tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&registration, "name = ?", name).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := tx.Where("agent_name = ?", name).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
			return err
		}
		var err error
		if cleared, err = deleteAgentOauthState(tx, name, false, ""); err != nil {
			return err
		}
		return tx.Delete(&tables.TableAgentRegistration{}, "name = ?", name).Error
	})
	if err == nil {
		s.removeAgentClientSecrets(ctx, name, cleared)
	}
	return err
}

// CreateAgentOauthClient stores client as the named agent's prepared OAuth
// client. It locks the registration row as registration writes do, so a write
// that replaces the agent's card URL or per_user_oauth settings either comes
// after the client is stored, and deletes it, or before, and the client is
// refused with ErrAgentSettingsChanged.
func (s *RDBConfigStore) CreateAgentOauthClient(ctx context.Context, name, agentCardURL string, settings *schemas.AgentPerUserOAuth, client *tables.TableOauthConfig) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var registration tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&registration, "name = ?", name).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrAgentSettingsChanged
			}
			return err
		}
		if !usesPerUserOAuth(registration.RuntimeAuth) || registration.AgentCardURL != agentCardURL || registration.RuntimeAuth.PerUserOAuth.DiffersFrom(settings) {
			return ErrAgentSettingsChanged
		}
		return tx.Create(client).Error
	})
}

// ResetAgentOauthClient deletes the named per_user_oauth agent's prepared
// client and pending sign-ins and marks its connections needs_reauth, under
// the registration row lock registration writes take. An agent that does not
// use per_user_oauth has no such state and answers ErrNotFound.
func (s *RDBConfigStore) ResetAgentOauthClient(ctx context.Context, name string) error {
	var cleared []tables.TableOauthConfig
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var registration tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&registration, "name = ?", name).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if !usesPerUserOAuth(registration.RuntimeAuth) {
			return ErrNotFound
		}
		var err error
		cleared, err = deleteAgentOauthState(tx, name, true, "an administrator re-registered the agent's OAuth client")
		return err
	})
	if err == nil {
		s.removeAgentClientSecrets(ctx, name, cleared)
	}
	return err
}

// ListAgentOauthConnections returns agent connections (credential rows of
// user and virtual key owners) matching filter, and the pending, unexpired
// sign-ins of bindings that have no connection yet, both newest first. A
// sign-in for a binding with a connection is a reconnect of that connection
// and is reported through it.
func (s *RDBConfigStore) ListAgentOauthConnections(ctx context.Context, filter AgentOauthConnectionsFilter) ([]tables.TableMCPOauthToken, []tables.TableMCPOauthFlow, error) {
	modes := filter.AuthModes
	if len(modes) == 0 {
		modes = []string{string(schemas.MCPAuthModeUser), string(schemas.MCPAuthModeVK)}
	}
	narrow := func(query *gorm.DB, table, modeColumn string) *gorm.DB {
		query = query.Where(table+".upstream_kind = ? AND "+table+"."+modeColumn+" IN ?", schemas.UpstreamKindAgent, modes)
		if len(filter.AgentNames) > 0 {
			query = query.Where(table+".agent_name IN ?", filter.AgentNames)
		}
		if len(filter.UserIDs) > 0 {
			query = query.Where(table+".user_id IN ?", filter.UserIDs)
		}
		if len(filter.VirtualKeyIDs) > 0 {
			query = query.Where(table+".virtual_key_id IN ?", filter.VirtualKeyIDs)
		}
		return query
	}
	var tokens []tables.TableMCPOauthToken
	tokenQuery := narrow(s.ScopedDB(ctx).Model(&tables.TableMCPOauthToken{}), "mcp_oauth_tokens", "auth_mode")
	if len(filter.Statuses) > 0 {
		tokenQuery = tokenQuery.Where("mcp_oauth_tokens.status IN ?", filter.Statuses)
	}
	if err := tokenQuery.Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_oauth_tokens.created_at DESC").Find(&tokens).Error; err != nil {
		return nil, nil, fmt.Errorf("failed to list agent OAuth connections: %w", err)
	}
	if len(filter.Statuses) > 0 && !slices.Contains(filter.Statuses, "pending") {
		return tokens, nil, nil
	}
	var flows []tables.TableMCPOauthFlow
	flowQuery := narrow(s.ScopedDB(ctx).Model(&tables.TableMCPOauthFlow{}), "mcp_oauth_flows", "flow_mode").
		Where("mcp_oauth_flows.status = ? AND mcp_oauth_flows.expires_at > ?", "pending", time.Now()).
		Where("NOT EXISTS (SELECT 1 FROM mcp_oauth_tokens t WHERE t.upstream_kind = mcp_oauth_flows.upstream_kind AND t.agent_name = mcp_oauth_flows.agent_name AND t.auth_mode = mcp_oauth_flows.flow_mode AND COALESCE(t.user_id, '') = COALESCE(mcp_oauth_flows.user_id, '') AND COALESCE(t.virtual_key_id, '') = COALESCE(mcp_oauth_flows.virtual_key_id, ''))")
	if err := flowQuery.Preload("VirtualKey", func(db *gorm.DB) *gorm.DB { return db.Select("id, name") }).
		Order("mcp_oauth_flows.created_at DESC").Find(&flows).Error; err != nil {
		return nil, nil, fmt.Errorf("failed to list agent OAuth sign-ins: %w", err)
	}
	return tokens, flows, nil
}

// usesPerUserOAuth reports whether auth is per_user_oauth.
func usesPerUserOAuth(auth *schemas.UpstreamAuth) bool {
	return auth != nil && auth.Type == schemas.MCPAuthTypePerUserOauth
}

// deleteAgentOauthState removes what the named agent's per-user OAuth left
// behind: its pending sign-ins and its prepared OAuth client, and its callers'
// credentials. keepTokens keeps the credentials, marked needs_reauth so each
// caller signs in again with the new client, for an agent that keeps
// per_user_oauth; otherwise they are deleted. It returns the deleted client,
// whose vault secrets the caller removes once the transaction commits
// (removeAgentClientSecrets), so a rolled-back write keeps them.
func deleteAgentOauthState(tx *gorm.DB, name string, keepTokens bool, reason string) ([]tables.TableOauthConfig, error) {
	upstream := schemas.AgentRef(name)
	if err := whereUpstream(tx, upstream).Delete(&tables.TableMCPOauthFlow{}).Error; err != nil {
		return nil, fmt.Errorf("failed to delete the OAuth sign-ins of agent %s: %w", name, err)
	}
	tokens := whereUpstream(tx.Model(&tables.TableMCPOauthToken{}), upstream)
	var err error
	if keepTokens {
		err = tokens.Where("status = ?", "active").Updates(needsReauthColumns(reason)).Error
	} else {
		err = tokens.Delete(&tables.TableMCPOauthToken{}).Error
	}
	if err != nil {
		return nil, fmt.Errorf("failed to clear the OAuth connections of agent %s: %w", name, err)
	}
	var clients []tables.TableOauthConfig
	if err := tx.Where("id = ?", tables.AgentOAuthConfigID(name)).Find(&clients).Error; err != nil {
		return nil, fmt.Errorf("failed to load the OAuth client of agent %s: %w", name, err)
	}
	// Deleted by ID, not as the loaded rows, so the vault callback leaves the
	// secrets until the transaction commits.
	if err := tx.Delete(&tables.TableOauthConfig{}, "id = ?", tables.AgentOAuthConfigID(name)).Error; err != nil {
		return nil, fmt.Errorf("failed to delete the OAuth client of agent %s: %w", name, err)
	}
	return clients, nil
}

// removeAgentClientSecrets removes the vault secrets of the named agent's OAuth
// clients a committed transaction deleted. A client prepared since then takes
// the same ID and vault path, so it holds the registration lock
// CreateAgentOauthClient takes, and skips a client whose ID is stored again.
func (s *RDBConfigStore) removeAgentClientSecrets(ctx context.Context, name string, clients []tables.TableOauthConfig) {
	if len(clients) == 0 || !schemas.VaultStoreWriteEnabled() {
		return
	}
	err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked []tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("name = ?", name).Find(&locked).Error; err != nil {
			return err
		}
		for i := range clients {
			var stored int64
			if err := tx.Model(&tables.TableOauthConfig{}).Where("id = ?", clients[i].ID).Count(&stored).Error; err != nil {
				return err
			}
			if stored > 0 {
				continue
			}
			base := schemas.VaultBasePath(clients[i].TableName(), clients[i].VaultPathKey())
			for _, err := range schemas.RemoveOwnedVaultSecretVars(ctx, base, &clients[i]) {
				if s.logger != nil {
					s.logger.Warn("failed to remove the vault secret of agent OAuth client %s: %v", clients[i].ID, err)
				}
			}
		}
		return nil
	})
	if err != nil && s.logger != nil {
		s.logger.Warn("failed to remove the vault secrets of agent %s's OAuth client: %v", name, err)
	}
}
