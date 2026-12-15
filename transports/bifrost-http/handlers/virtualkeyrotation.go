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
// reloads in-memory governance, then reads the key back (the written key when
// that read fails) and hydrates VK-scoped model-config governance onto it. When
// the reload fails after the commit it returns the written key with a
// *lib.SavedNotAppliedError, so the caller can still hand out the new value.
// Callers passing a background context run unscoped by DAC, which is intended
// for system-initiated rotation.
func (r *VirtualKeyRotator) RotateVirtualKey(ctx context.Context, vkID string) (*configstoreTables.TableVirtualKey, error) {
	vk, err := r.configStore.GetVirtualKey(ctx, vkID)
	if err != nil {
		return nil, err
	}
	oldValue := vk.Value.GetValue()
	vk.Value = *schemas.NewSecretVar(governance.GenerateVirtualKey())
	newValue := vk.Value
	if vk.Value.GetValue() == oldValue {
		return nil, fmt.Errorf("generated virtual key matched existing value")
	}
	// RotatedAt marks this update as a rotation, making the grace-period fields
	// authoritative in UpdateVirtualKey (a plain update carries them over
	// instead). With a cooldown the retired value keeps authenticating until
	// the expiry; repeated rotation overwrites the previous value, so only one
	// grace value exists at a time and the second-oldest dies immediately.
	now := time.Now().UTC()
	vk.RotatedAt = &now
	if cooldown := r.VKRotationCooldown(ctx); cooldown > 0 {
		vk.PreviousValue = *schemas.NewSecretVar(oldValue)
		expiresAt := now.Add(cooldown)
		vk.PreviousValueExpiresAt = &expiresAt
	} else {
		vk.ClearPreviousValue()
	}
	// MCP OAuth grants minted in vk mode are bound to this key's row id, not to
	// its value, so they would keep refreshing under the new value forever, and a
	// consented code not yet exchanged would mint a fresh grant after the fact.
	// Rotation is the response to a value that may have leaked, and everything
	// obtained with that value has to go with it; the cooldown applies to the
	// retired value itself, not to what was minted from it. Revoking the grants
	// and storing the new value commit in one transaction: if either fails,
	// neither happens, and in-memory governance is reloaded only after commit.
	var revokedGrants int64
	if err := r.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		var err error
		if revokedGrants, err = r.configStore.RevokeOAuth2GrantsBySubject(ctx, string(schemas.MCPAuthModeVK), vk.ID, tx); err != nil {
			return fmt.Errorf("failed to revoke the virtual key's MCP OAuth grants, rotation aborted: %w", err)
		}
		return r.configStore.UpdateVirtualKey(ctx, vk, tx)
	}); err != nil {
		return nil, err
	}
	if revokedGrants > 0 {
		logger.Debug(oauth2TokenLogPrefix+" event=family.revoked at=%s reason=virtual_key_rotated virtual_key_id=%s revoked_rows=%d",
			time.Now().UTC().Format(time.RFC3339Nano), vk.ID, revokedGrants)
	}
	if err := r.governanceManager.ReloadVirtualKey(ctx, vk.ID); err != nil {
		vk.Value = newValue // saving encrypted the value in place
		hydrateVKGovernanceFromStore(ctx, r.configStore, vk)
		return vk, &lib.SavedNotAppliedError{Err: fmt.Errorf("virtual key rotated in database but failed to reload in-memory state: %w", err)}
	}
	// The rotated value is shown once, so a read-back that still fails after the retries a reload
	// gives its re-read answers with the row as written rather than losing the value.
	preloadedVk, err := lib.ReadDBRowWithRetries(ctx, func(readCtx context.Context) (*configstoreTables.TableVirtualKey, error) {
		return r.configStore.GetVirtualKey(readCtx, vk.ID)
	})
	if err != nil {
		logger.Error("failed to load relationships for rotated VK: %v", err)
		vk.Value = newValue // saving encrypted the value in place
		preloadedVk = vk
	}
	hydrateVKGovernanceFromStore(ctx, r.configStore, preloadedVk)
	return preloadedVk, nil
}
