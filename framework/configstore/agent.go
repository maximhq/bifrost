package configstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrAgentExists is returned when creating or renaming an agent to a name another agent has.
var ErrAgentExists = errors.New("agent already exists")

// cloneUpstreamAuth returns a deep copy of auth, so a stored row never aliases the caller's
// credential maps and slices.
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
	if auth.TLS != nil {
		tlsConfig := *auth.TLS
		tlsConfig.CACertPEM = auth.TLS.CACertPEM.Clone()
		tlsConfig.ClientCertPEM = auth.TLS.ClientCertPEM.Clone()
		tlsConfig.ClientKeyPEM = auth.TLS.ClientKeyPEM.Clone()
		clone.TLS = &tlsConfig
	}
	return &clone
}

// registrationToTable flattens the domain registration into the columns the registration row
// stores, cloning its credentials.
func registrationToTable(r *schemas.AgentRegistration) tables.TableAgentRegistration {
	return tables.TableAgentRegistration{ID: r.ID, Name: r.Name, AgentCardURL: r.AgentCardURL, Enabled: r.Enabled, AllowByDefault: r.AllowByDefault, ForwardAcceptedCredential: r.ForwardAcceptedCredential, ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth, DiscoveryAuth: cloneUpstreamAuth(r.DiscoveryAuth), CredentialOrigins: slices.Clone(r.CredentialOrigins), RequirePublicTarget: r.RequirePublicTarget, RuntimeAuth: cloneUpstreamAuth(r.RuntimeAuth), ConfigHash: r.ConfigHash, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// tableToRegistration rebuilds the domain registration from its row and its grant
// rows. Grants are sorted here so the runtime can binary-search authorization
// without re-sorting, and a credential is reconstructed only when a usable secret
// exists.
func tableToRegistration(r tables.TableAgentRegistration, grants []string) schemas.AgentRegistration {
	sort.Strings(grants)
	return schemas.AgentRegistration{ID: r.ID, Name: r.Name, AgentCardURL: r.AgentCardURL, Enabled: r.Enabled, AllowByDefault: r.AllowByDefault, ForwardAcceptedCredential: r.ForwardAcceptedCredential, ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth, DiscoveryAuth: r.DiscoveryAuth, RuntimeAuth: r.RuntimeAuth, CredentialOrigins: slices.Clone(r.CredentialOrigins), RequirePublicTarget: r.RequirePublicTarget, VirtualKeyIDs: grants, ConfigHash: r.ConfigHash, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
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

// CreateAgentRegistration persists a registration under a new ID, whatever ID it carries, which is
// written back into registration, and its direct virtual-key grants in one transaction, so a
// caller never observes an agent without its intended grants or grants without their agent.
// Referenced virtual keys are validated first. A name already taken is ErrAgentExists, also when
// another create takes it after the check, which the database's unique name refuses.
func (s *RDBConfigStore) CreateAgentRegistration(ctx context.Context, registration *schemas.AgentRegistration) error {
	registration.ID = uuid.NewString()
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
			return fmt.Errorf("%w: %s", ErrAgentExists, registration.Name)
		}
		row := registrationToTable(registration)
		if err := tx.Create(&row).Error; err != nil {
			if err = s.parseGormError(err); errors.Is(err, ErrAlreadyExists) {
				return fmt.Errorf("%w: %s", ErrAgentExists, registration.Name)
			}
			return err
		}
		// enabled has a default:true, which gorm writes in place of a false on insert, so a disabled
		// registration is stored disabled by a write of its own.
		if !registration.Enabled {
			if err := tx.Model(&tables.TableAgentRegistration{}).Where("id = ?", registration.ID).UpdateColumn("enabled", false).Error; err != nil {
				return err
			}
		}
		for _, vkID := range registration.VirtualKeyIDs {
			if err := tx.Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: vkID, AgentID: registration.ID, CreatedAt: registration.CreatedAt}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdateAgentRegistration replaces the name, settings and grants of the registration
// registration.ID names, transactionally: ErrNotFound when no agent has that ID, and
// ErrAgentExists when another agent has its name. The existing row is locked for update so
// concurrent writers cannot interleave, the immutable creation time is carried forward, and grants
// owned by this agent are deleted and rewritten so the request's list becomes the exact effective
// set.
func (s *RDBConfigStore) UpdateAgentRegistration(ctx context.Context, registration *schemas.AgentRegistration) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableAgentRegistration
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "id = ?", registration.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if registration.Name != existing.Name {
			var count int64
			if err := tx.Model(&tables.TableAgentRegistration{}).Where("name = ? AND id <> ?", registration.Name, existing.ID).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return fmt.Errorf("%w: %s", ErrAgentExists, registration.Name)
			}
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
		fields := []string{"name", "agent_card_url", "enabled", "allow_by_default", "forward_accepted_credential", "forward_accepted_credential_overrides_auth", "discovery_auth", "credential_origins", "require_public_target", "runtime_auth", "encryption_status", "updated_at"}
		if registration.ConfigHash != "" {
			fields = append(fields, "config_hash")
		}
		if err := tx.Model(&row).Select(fields).Updates(&row).Error; err != nil {
			if errors.Is(s.parseGormError(err), ErrAlreadyExists) {
				return fmt.Errorf("%w: %s", ErrAgentExists, registration.Name)
			}
			return err
		}
		if err := tx.Where("agent_id = ?", existing.ID).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
			return err
		}
		for _, vkID := range registration.VirtualKeyIDs {
			if err := tx.Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: vkID, AgentID: existing.ID, CreatedAt: registration.UpdatedAt}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ListAgentRegistrations loads every registration plus all grants in two ordered
// queries and joins them in memory, avoiding a per-agent grant query during startup
// reload. Deterministic ordering keeps reload and API output stable. Registration
// rows are read on ScopedDB, so a request-driven read honors the caller's DAC scope;
// startup and cluster reloads carry no scope and see every agent.
func (s *RDBConfigStore) ListAgentRegistrations(ctx context.Context) ([]schemas.AgentRegistration, error) {
	var rows []tables.TableAgentRegistration
	if err := s.ScopedDB(ctx).Order("created_at ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	var grants []tables.TableVirtualKeyAgentGrant
	if err := s.DB().WithContext(ctx).Order("agent_id ASC, virtual_key_id ASC").Find(&grants).Error; err != nil {
		return nil, err
	}
	byAgent := make(map[string][]string)
	for _, grant := range grants {
		byAgent[grant.AgentID] = append(byAgent[grant.AgentID], grant.VirtualKeyID)
	}
	result := make([]schemas.AgentRegistration, 0, len(rows))
	for _, row := range rows {
		result = append(result, tableToRegistration(row, byAgent[row.ID]))
	}
	return result, nil
}

// GetAgentRegistration loads the registration with this ID with its grants, translating a missing
// row into ErrNotFound so handlers can map it to a 404 without inspecting GORM errors.
// The row is read on ScopedDB, so an agent outside the caller's DAC scope is also
// ErrNotFound, and the management routes that read it first answer 404 for it.
func (s *RDBConfigStore) GetAgentRegistration(ctx context.Context, id string) (*schemas.AgentRegistration, error) {
	var row tables.TableAgentRegistration
	if err := s.ScopedDB(ctx).First(&row, "config_agent_registrations.id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var grants []string
	if err := s.DB().WithContext(ctx).Model(&tables.TableVirtualKeyAgentGrant{}).Where("agent_id = ?", id).Order("virtual_key_id ASC").Pluck("virtual_key_id", &grants).Error; err != nil {
		return nil, err
	}
	result := tableToRegistration(row, grants)
	return &result, nil
}

// GetAgentIDsByName returns the ID of each named agent that exists, by name, for resolving the
// agents config.json names and the name a gateway URL carries.
func (s *RDBConfigStore) GetAgentIDsByName(ctx context.Context, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	if len(names) == 0 {
		return out, nil
	}
	var rows []tables.TableAgentRegistration
	if err := s.DB().WithContext(ctx).Select("name, id").Where("name IN ?", names).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Name] = row.ID
	}
	return out, nil
}

// ValidateAgentGrants checks a holder's agent grants, which name each agent by ID, against the
// store: every agent is named once and exists. Errors wrap ErrInvalidAgentGrant, so a handler can
// answer 400. Any holder's grants can be checked, since they share these rules.
func ValidateAgentGrants[G tables.AgentGrant](db *gorm.DB, grants []G) error {
	ids := make([]string, 0, len(grants))
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		id := g.GetAgentID()
		if id == "" {
			return fmt.Errorf("%w: agent_id cannot be empty", ErrInvalidAgentGrant)
		}
		if seen[id] {
			return fmt.Errorf("%w: duplicate agent_id: %s", ErrInvalidAgentGrant, id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	var found []string
	if err := db.Model(&tables.TableAgentRegistration{}).Where("id IN ?", ids).Order("id ASC").Pluck("id", &found).Error; err != nil {
		return err
	}
	if len(found) != len(ids) {
		return fmt.Errorf("%w: agents were not found: %s", ErrInvalidAgentGrant, strings.Join(missingFrom(ids, found), ", "))
	}
	return nil
}

// ReplaceVirtualKeyAgentGrants writes the same join table from the virtual-key side,
// so grants can be managed from either the agent APIs or the virtual-key APIs with
// identical results. Each grant names its agent by ID. It accepts an optional caller
// transaction so a virtual-key create/update can commit its grants atomically with
// the rest of that request, and otherwise opens its own. The virtual key row is
// locked for update, the grants are checked with ValidateAgentGrants before any
// write, and only the grants owned by this virtual key are replaced: an empty list
// clears them all, while omitting the field is the caller's decision not to call
// this at all.
func (s *RDBConfigStore) ReplaceVirtualKeyAgentGrants(ctx context.Context, virtualKeyID string, grants []tables.TableVirtualKeyAgentGrant, tx ...*gorm.DB) error {
	txDB := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		txDB = tx[0]
	} else {
		return txDB.WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.ReplaceVirtualKeyAgentGrants(ctx, virtualKeyID, grants, transaction)
		})
	}

	var virtualKey tables.TableVirtualKey
	if err := txDB.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).First(&virtualKey, "id = ?", virtualKeyID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}

	if err := ValidateAgentGrants(txDB.WithContext(ctx), grants); err != nil {
		return err
	}
	ids := make([]string, 0, len(grants))
	for _, g := range grants {
		ids = append(ids, g.AgentID)
	}
	sort.Strings(ids)
	if err := txDB.WithContext(ctx).Where("virtual_key_id = ?", virtualKeyID).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, id := range ids {
		if err := txDB.WithContext(ctx).Create(&tables.TableVirtualKeyAgentGrant{VirtualKeyID: virtualKeyID, AgentID: id, CreatedAt: now}).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteAgentRegistration removes the agent with this ID, its grants and then the registration in
// one transaction, so no grant row can outlive the agent it references. A missing registration is
// reported as ErrNotFound rather than silently succeeding.
func (s *RDBConfigStore) DeleteAgentRegistration(ctx context.Context, id string) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("agent_id = ?", id).Delete(&tables.TableVirtualKeyAgentGrant{}).Error; err != nil {
			return err
		}
		result := tx.Delete(&tables.TableAgentRegistration{}, "id = ?", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}
