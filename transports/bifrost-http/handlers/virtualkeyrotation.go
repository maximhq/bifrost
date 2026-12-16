// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file holds the reusable virtual key rotation implementation shared by the
// rotate endpoints and background producers such as enterprise scheduled rotation.
package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"gorm.io/gorm"
)

// VirtualKeyRotator rotates a virtual key's value exactly the way
// POST /api/governance/virtual-keys/{vk_id}/rotate does, so every producer
// (manual endpoint, bulk endpoint, scheduled enterprise rotation) shares one
// implementation of the cooldown / previous-value rules.
type VirtualKeyRotator struct {
	configStore       configstore.ConfigStore
	governanceManager GovernanceManager
	live              *livestore.Store // holds the client settings, read for the cooldown
}

// NewVirtualKeyRotator builds a rotator over the given store and governance
// manager. The manager is what reloads the rotated key into in-memory
// enforcement (and, in enterprise, gossips it to cluster peers).
// The cooldown is read from the client settings in live on each rotation; it fails when live is nil
// or holds none.
func NewVirtualKeyRotator(configStore configstore.ConfigStore, governanceManager GovernanceManager, live *livestore.Store) (*VirtualKeyRotator, error) {
	if live == nil {
		return nil, fmt.Errorf("virtual key rotator: %w", livestore.ErrNoLiveStore)
	}
	if live.Singletons.ClientSettings.Get() == nil {
		return nil, fmt.Errorf("virtual key rotator: %w", livestore.ErrNoClientSettings)
	}
	return &VirtualKeyRotator{configStore: configStore, governanceManager: governanceManager, live: live}, nil
}

// VKRotationCooldown returns the rotation grace period from the client settings
// record every node keeps current; zero (an immediate flip) when none is set.
func (r *VirtualKeyRotator) VKRotationCooldown(ctx context.Context) time.Duration {
	return r.live.Singletons.ClientSettings.Get().VKRotationCooldown.D()
}

// RotateVirtualKey generates a fresh value for the virtual key, applies the
// cooldown rules (the retired value stays valid until now+cooldown, or is
// dropped immediately when no cooldown is configured), persists the change,
// reloads in-memory governance, then reads the key back and hydrates VK-scoped
// model-config governance onto it. When that read fails, the answer is the row
// the rotation stored with the relations of the read made before the write, so
// it always carries the new value. When the reload fails after the commit it
// returns that same answer with a *lib.SavedNotAppliedError, so the caller can
// still hand out the new value.
// Callers passing a background context run unscoped by DAC, which is intended
// for system-initiated rotation.
func (r *VirtualKeyRotator) RotateVirtualKey(ctx context.Context, vkID string) (*configstoreTables.TableVirtualKey, error) {
	vk, err := r.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		return nil, err
	}
	// The key read above answers "does it exist, and may this caller see it" and
	// carries the relations for the answer. It is not what gets written: another
	// request can commit between that read and this write (an admin switching the
	// key off), so the store rotates the row as it is under the row lock and writes
	// only the value, the grace-period fields and rotated_at. With a cooldown the
	// retired value keeps authenticating until the expiry; repeated rotation
	// overwrites the previous value, so only one grace value exists at a time and
	// the second-oldest dies immediately.
	newValue := governance.GenerateVirtualKey()
	cooldown := r.VKRotationCooldown(ctx)
	// MCP OAuth grants minted in vk mode are bound to this key's row id, not to
	// its value, so they would keep refreshing under the new value forever, and a
	// consented code not yet exchanged would mint a fresh grant after the fact.
	// Rotation is the response to a value that may have leaked, and everything
	// obtained with that value has to go with it; the cooldown applies to the
	// retired value itself, not to what was minted from it. Revoking the grants
	// and storing the new value commit in one transaction: if either fails,
	// neither happens, and in-memory governance is reloaded only after commit.
	var revokedGrants int64
	var rotated *configstoreTables.TableVirtualKey
	if err := r.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var err error
		if revokedGrants, err = r.configStore.RevokeOAuth2GrantsBySubject(ctx, string(schemas.MCPAuthModeVK), vk.ID, tx); err != nil {
			return fmt.Errorf("failed to revoke the virtual key's MCP OAuth grants, rotation aborted: %w", err)
		}
		rotated, err = r.configStore.RotateVirtualKeyValue(ctx, vk.ID, newValue, cooldown, tx)
		return err
	}); err != nil {
		return nil, err
	}
	if revokedGrants > 0 {
		logger.Debug(oauth2TokenLogPrefix+" event=family.revoked at=%s reason=virtual_key_rotated virtual_key_id=%s revoked_rows=%d",
			time.Now().UTC().Format(time.RFC3339Nano), vk.ID, revokedGrants)
	}
	reloadErr := r.governanceManager.ReloadVirtualKey(ctx, vk.ID)
	// The answer comes from the database, whatever the reload returned: the key read again after
	// the commit, with its relations as they are stored now. The read is retried like any row read
	// back after a write. The rotated value is shown once, so a read-back that still fails answers
	// with the row the rotation stored rather than losing the value.
	stored, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*configstoreTables.TableVirtualKey, error) {
		return r.configStore.GetVirtualKey(readCtx, vk.ID)
	})
	if err != nil {
		logger.Error("failed to load relationships for rotated VK: %v", err)
	}
	if err != nil || stored == nil {
		stored = rotatedKeyWithRelations(rotated, vk)
	}
	hydrateVKGovernanceFromStore(ctx, r.configStore, stored)
	if reloadErr != nil {
		return stored, &lib.SavedNotAppliedError{Err: fmt.Errorf("virtual key rotated in database but failed to reload in-memory state: %w", reloadErr)}
	}
	return stored, nil
}

// rotatedKeyWithRelations is the answer when the key could not be read again after the
// rotation: the row as the rotation stored it, so a column another request changed since the
// first read is not answered from that read. Relations come from the first read, but an owner
// or rate limit is carried only when it still matches the stored row's foreign key.
func rotatedKeyWithRelations(rotated, read *configstoreTables.TableVirtualKey) *configstoreTables.TableVirtualKey {
	out := *rotated
	out.ProviderConfigs, out.MCPConfigs, out.AgentGrants, out.RelayGrants = read.ProviderConfigs, read.MCPConfigs, read.AgentGrants, read.RelayGrants
	out.RelayConfigs, out.Budgets = read.RelayConfigs, read.Budgets
	out.IsAccessProfileManaged, out.AssignedUser, out.AssigneeResolved = read.IsAccessProfileManaged, read.AssignedUser, read.AssigneeResolved
	if read.Team != nil && out.TeamID != nil && read.Team.ID == *out.TeamID {
		out.Team = read.Team
	}
	if read.Customer != nil && out.CustomerID != nil && read.Customer.ID == *out.CustomerID {
		out.Customer = read.Customer
	}
	if read.BusinessUnit != nil && out.BusinessUnitID != nil && read.BusinessUnit.ID == *out.BusinessUnitID {
		out.BusinessUnit = read.BusinessUnit
	}
	if read.RateLimit != nil && out.RateLimitID != nil && read.RateLimit.ID == *out.RateLimitID {
		out.RateLimit = read.RateLimit
	}
	return &out
}
